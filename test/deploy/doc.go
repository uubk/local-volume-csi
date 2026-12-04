// SPDX-License-Identifier: Apache-2.0

// Package deploy asserts facts about the deployment artefacts that
// nothing else in this repository can: the container images are built
// from statically linked binaries, and the generated kustomize base
// carries every field the architecture makes load-bearing.
package deploy
