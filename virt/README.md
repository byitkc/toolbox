# libvirt VM Tools

## `virt-reboot`

Puts running KVM/libvirt VMs to sleep before a host reboot, records which ones it slept, and wakes those back up afterwards.

```
go build -o virt-reboot ./virt/virt-reboot      # or: go install github.com/byitkc/toolbox/virt/virt-reboot@latest

sudo ./virt-reboot sleep          # sleep every running/paused VM
sudo reboot
sudo ./virt-reboot wake           # wake every VM that sleep recorded
sudo ./virt-reboot status         # recorded VMs and their current state
```

- Talks to libvirt directly over its socket ([go-libvirt](https://github.com/digitalocean/go-libvirt), pure Go). Doesn't need `virsh` or cgo.
- Sleep does a managed save (same as `virsh managedsave`), which writes each VM's memory to disk and stops it, so the VM survives the reboot. Wake starts the VM (same as `virsh start`), which resumes it from that image in the state it was saved in (running or paused).
- Pass VM names to act on only those: `sleep web01 db01`, `wake web01`.
- Slept VMs are recorded in `/root/.local/state/toolbox/virt-reboot-scripts.json` (override with `$VIRT_REBOOT_STATE`). A VM is removed from the list once it is awake. Running sleep again adds to the list instead of replacing it. A VM that fails to wake stays in the list, so you can rerun wake.
- Transient domains (not defined with `virsh define`) can't be managed-saved and are skipped with a warning.
- Connects to `qemu:///system` unless `$LIBVIRT_DEFAULT_URI` or `-c URI` says otherwise.
- Exits 1 if any VM failed to sleep or wake, 2 on bad usage.
- Don't combine with an enabled `libvirt-guests.service` set to suspend on shutdown: both would try to save the same VMs.

Requires root, because the state file lives in `/root`.
