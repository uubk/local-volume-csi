# Development environment

The quota engine makes real `quotactl` and `ioctl` calls against real XFS
filesystems. That needs a Linux kernel ≥ 5.14 and root. On macOS, use Lima:

```
make dev-vm          # create/start the VM (first run downloads an image)
make dev-vm-test     # run the integration suite inside it
```

On Linux with root available, skip the VM:

```
make test-integration
```

`make test` runs only the unit tests and needs neither root nor Linux.
