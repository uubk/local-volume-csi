// SPDX-License-Identifier: Apache-2.0

// Package volumefs performs the filesystem half of a volume's lifecycle:
// its directory, its.meta descriptor, and the /etc/projects projection.
package volumefs

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

// MetaDirName is the single non-volume entry in a pool root. Keeping it to
// exactly one makes an orphan scan of the pool unambiguous.
const MetaDirName = ".meta"

// DescriptorVersion is the descriptor's schema version. It exists so a
// field arriving later — `claim`, once the controller can supply it — is a
// non-event for readers written against v1.
const DescriptorVersion = 1

// PhaseReleasing mirrors v1alpha1.VolumePhaseReleasing. It is duplicated
// rather than imported to keep this package free of Kubernetes types; the
// value is fixed by the CRD.
const PhaseReleasing = "Releasing"

// Claim identifies the PVC a volume backs.
type Claim struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
}

// Descriptor is the on-disk record of a volume. Plain JSON is readable without
// special tools and survives backups that omit extended attributes.
type Descriptor struct {
	Version        int    `json:"v"`
	VolumeID       string `json:"volumeID"`
	NodeID         string `json:"nodeID"`
	Pool           string `json:"pool"`
	Path           string `json:"path"`
	RequestedBytes int64  `json:"requestedBytes"`
	InodeLimit     int64  `json:"inodeLimit"`
	ProjectID      uint32 `json:"projectID"`
	Provenance     string `json:"provenance"`
	Phase          string `json:"phase"`

	// QuotaMode and OvercommitPercent exist so a recovery reading this
	// descriptor can reconstruct a LocalVolume.spec without
	// guessing. Guessing Enforce for a volume deliberately left in Account
	// would silently change its behaviour on restore — for an
	// adopted volume already over its nominal size, into immediate ENOSPC.
	QuotaMode         string `json:"quotaMode"`
	OvercommitPercent int32  `json:"overcommitPercent"`

	// Claim has no omitempty on purpose: it must serialise as an explicit
	// null until the controller can supply it. Omitting the key would make
	// "the writer did not know" indistinguishable from "an older writer
	// had no such field".
	Claim *Claim `json:"claim"`

	UpdatedAt time.Time `json:"updatedAt"`
}

// MetaDir returns a pool's descriptor directory.
func MetaDir(poolRoot string) string { return filepath.Join(poolRoot, MetaDirName) }

// DescriptorPath returns one volume's descriptor file.
func DescriptorPath(poolRoot, volumeID string) string {
	return filepath.Join(MetaDir(poolRoot), volumeID+".json")
}

// WriteDescriptor writes a descriptor atomically: temp file, fsync, rename,
// then fsync the directory. A torn descriptor is worse than none, because
// recovery reads `phase` to tell an interrupted delete from data that
// something else destroyed.
func WriteDescriptor(poolRoot string, d Descriptor) error {
	if d.Version == 0 {
		d.Version = DescriptorVersion
	}
	if d.UpdatedAt.IsZero() {
		d.UpdatedAt = time.Now().UTC().Truncate(time.Second)
	}

	dir := MetaDir(poolRoot)
	// os.Mkdir, never MkdirAll: a missing pool root means the intended
	// filesystem is not mounted, and creating it would place the pool on
	// the root filesystem where quotas do not apply and the node would
	// fill / while reporting healthy. CreateVolumeDir's
	// os.Mkdir depends on this precondition surviving.
	created := false
	switch err := os.Mkdir(dir, 0o700); {
	case err == nil:
		created = true
	case os.IsExist(err):
		// Already there — fall through to re-assert the mode.
	default:
		return fmt.Errorf("creating %s: %w", dir, err)
	}
	// os.Mkdir honours the umask too, so an existing or freshly created
	// directory may be more permissive than asked. Descriptors are ours.
	if err := os.Chmod(dir, 0o700); err != nil {
		return fmt.Errorf("chmod %s: %w", dir, err)
	}
	if created {
		// Make the new.meta entry in poolRoot durable. Without this, a
		// crash right after creation can lose the directory entry even
		// though.meta/'s own contents were synced, leaving the first
		// descriptor in a pool unreadable.
		if err := fsyncDir(poolRoot); err != nil {
			return err
		}
	}

	encoded, err := encodeDescriptor(d)
	if err != nil {
		return err
	}
	return writeFileAtomic(DescriptorPath(poolRoot, d.VolumeID), encoded, 0o600)
}

func encodeDescriptor(d Descriptor) ([]byte, error) {
	encoded, err := json.MarshalIndent(d, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("encoding descriptor for %s: %w", d.VolumeID, err)
	}
	return append(encoded, '\n'), nil
}

// ReadDescriptor loads one volume's descriptor.
func ReadDescriptor(poolRoot, volumeID string) (*Descriptor, error) {
	raw, err := os.ReadFile(DescriptorPath(poolRoot, volumeID))
	if err != nil {
		return nil, err
	}
	var d Descriptor
	if err := json.Unmarshal(raw, &d); err != nil {
		return nil, fmt.Errorf("parsing descriptor for %s: %w", volumeID, err)
	}
	return &d, nil
}

// MarkReleasing is step one of teardown: record the intent before removing
// anything. A descriptor marked Releasing with no directory is an
// interrupted delete and is safe to finish; one marked Ready with no
// directory means something else destroyed the data, which must never be
// quietly cleaned up.
//
// On a full filesystem there is no room for the new file an atomic write
// needs, so the existing one is overwritten where it is. A crash can tear it
// then, which is acceptable only here: the volume is being deleted, and an
// unreadable descriptor is marked again when teardown resumes.
func MarkReleasing(poolRoot, volumeID string) error {
	d, err := ReadDescriptor(poolRoot, volumeID)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return err
	case err != nil:
		d = &Descriptor{Version: DescriptorVersion, VolumeID: volumeID}
	}
	d.Phase = PhaseReleasing
	d.UpdatedAt = time.Now().UTC().Truncate(time.Second)
	err = WriteDescriptor(poolRoot, *d)
	if !errors.Is(err, syscall.ENOSPC) {
		return err
	}
	encoded, encodeErr := encodeDescriptor(*d)
	if encodeErr != nil {
		return encodeErr
	}
	return overwriteFile(DescriptorPath(poolRoot, volumeID), encoded)
}

// RemoveDescriptor is the last step of teardown. A descriptor that is
// already gone is not an error: teardown must be resumable after a crash
// between steps.
func RemoveDescriptor(poolRoot, volumeID string) error {
	if err := os.Remove(DescriptorPath(poolRoot, volumeID)); err != nil {
		if !os.IsNotExist(err) {
			return err
		}
		// Nothing was unlinked. If.meta is gone too there is nothing to
		// make durable, and a pool wiped by a clean node rebuild
		// must not fail finalizer cleanup forever.
		if _, statErr := os.Stat(MetaDir(poolRoot)); os.IsNotExist(statErr) {
			return nil
		}
	}
	return fsyncDir(MetaDir(poolRoot))
}

// fsyncDir makes a rename or unlink durable. Without it the directory entry
// can still be lost on power failure even though the file's own data was
// synced.
func fsyncDir(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return fmt.Errorf("opening %s: %w", dir, err)
	}
	// Read-only handle opened solely to fsync the directory entry below;
	// a failing Close here cannot lose data.
	defer func() { _ = f.Close() }()
	if err := f.Sync(); err != nil {
		return fmt.Errorf("syncing %s: %w", dir, err)
	}
	return nil
}

// overwriteFile replaces an existing file's content in the blocks it already
// has. It truncates last, because blocks given up first might not come back.
func overwriteFile(path string, data []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		return fmt.Errorf("opening %s to overwrite it: %w", path, err)
	}
	_, err = f.WriteAt(data, 0)
	if err == nil {
		err = f.Truncate(int64(len(data)))
	}
	if err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return fmt.Errorf("overwriting %s: %w", path, err)
	}
	return nil
}

// writeFileAtomic writes data to path via a uniquely named temp file and a
// rename, so a reader never observes a partial file and a crash cannot
// leave one.
func writeFileAtomic(path string, data []byte, perm os.FileMode) (err error) {
	dir := filepath.Dir(path)

	f, err := os.CreateTemp(dir, filepath.Base(path)+".tmp*")
	if err != nil {
		return fmt.Errorf("creating a temp file in %s: %w", dir, err)
	}
	tmp := f.Name()
	defer func() {
		if err != nil {
			_ = os.Remove(tmp)
		}
	}()

	if err = f.Chmod(perm); err != nil {
		// The Chmod error is already captured in err and returned below;
		// a second error from this Close would only obscure it.
		_ = f.Close()
		return fmt.Errorf("chmod %s: %w", tmp, err)
	}
	if _, err = f.Write(data); err != nil {
		// The Write error is already captured in err and returned below;
		// a second error from this Close would only obscure it.
		_ = f.Close()
		return fmt.Errorf("writing %s: %w", tmp, err)
	}
	if err = f.Sync(); err != nil {
		// The Sync error is already captured in err and returned below;
		// a second error from this Close would only obscure it.
		_ = f.Close()
		return fmt.Errorf("syncing %s: %w", tmp, err)
	}
	if err = f.Close(); err != nil {
		return fmt.Errorf("closing %s: %w", tmp, err)
	}

	if err = os.Rename(tmp, path); err != nil {
		return fmt.Errorf("renaming %s: %w", tmp, err)
	}
	return fsyncDir(dir)
}
