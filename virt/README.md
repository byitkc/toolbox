# libvirt VM Tools

## `sleepyboot`

Puts running KVM/libvirt VMs to sleep before a host reboot, records which ones it slept, and wakes those back up afterwards.

```
make && sudo make install         # from the repo root: installs /usr/bin/sleepyboot

sudo sleepyboot sleep          # sleep every running/paused VM
sudo reboot
sudo sleepyboot wake           # wake every VM that sleep recorded
sudo sleepyboot status         # recorded VMs and their current state

sudo sleepyboot auto           # sleep, reboot, ask the first user to log in to wake them
```

- Talks to libvirt directly over its socket ([go-libvirt](https://github.com/digitalocean/go-libvirt), pure Go). Doesn't need `virsh` or cgo. Uses `cryptsetup`, `findmnt`, `lsblk`, `mount` and `systemctl` for LUKS volumes and `auto`.
- Sleep does a managed save (same as `virsh managedsave`), which writes each VM's memory to disk and stops it, so the VM survives the reboot. Wake starts the VM (same as `virsh start`), which resumes it from that image in the state it was saved in (running or paused).
- Pass VM names to act on only those: `sleep web01 db01`, `wake web01`.
- Slept VMs are recorded in `/root/.local/state/toolbox/sleepyboot.json` (override with `$SLEEPYBOOT_STATE`). A VM is removed from the list once it is awake. Running sleep again adds to the list instead of replacing it. A VM that fails to wake stays in the list, so you can rerun wake.
- Transient domains (not defined with `virsh define`) can't be managed-saved and are skipped with a warning.
- Connects to `qemu:///system` unless `$LIBVIRT_DEFAULT_URI` or `-c URI` says otherwise.
- Exits 1 if any VM failed to sleep or wake, 2 on bad usage.
- Don't combine with an enabled `libvirt-guests.service` set to suspend on shutdown: both would try to save the same VMs.

Requires root, because the state file lives in `/root`.

### Encrypted (LUKS) VM storage

When sleep saves a VM whose disk files are on a filesystem inside a LUKS container, it records that volume: the dm-crypt name, the LUKS UUID (device names like `nvme0n1` can change across boots), the mount point, the filesystem type and the mount options. Before waking anything, wake opens each recorded volume that isn't mounted (`cryptsetup open UUID=… <name>`) and mounts it. `sudo sleepyboot wake` lets cryptsetup ask for the passphrase on your terminal. The login prompt asks for it without echoing it. Only file-backed disks are checked; block-device disks aren't.

### `auto`

`sudo sleepyboot auto` does the whole reboot:

1. Writes `/etc/systemd/system/sleepyboot-prompt.service` and `/etc/profile.d/sleepyboot.sh`, then enables the service.
2. Sleeps every running/paused VM. If any VM can't be slept (for example a transient domain), it stops here and doesn't reboot, since rebooting would kill that VM.
3. Reboots.

After the reboot, the service (`sleepyboot on-boot`, running as root) listens on `/run/sleepyboot.sock`. The login hook runs `sleepyboot prompt` in interactive local login shells (console; bash and zsh). The first user to log in locally who is root or in the `libvirt` group sees the slept VMs, is asked `Wake them now? [Y/n]`, and is asked for any LUKS passphrases. The service then unlocks, mounts and wakes everything, and shows the output in that user's terminal.

- Answering yes or no settles it: the socket goes away, the service disables itself, and nobody else is asked. Answering no leaves the VMs asleep for a later `sudo sleepyboot wake`.
- Closing the prompt, pressing Ctrl-C or giving a non-answer leaves it pending for the next login. A wrong passphrase also leaves it pending; run `sleepyboot prompt` to try again.
- SSH logins aren't asked. They get a warning that VMs are still asleep and to run `sudo sleepyboot wake`, which asks for the LUKS passphrase on the terminal and wakes everything. Once that leaves nothing to wake, it stops and disables the service, so later logins aren't asked or warned. Running `sleepyboot prompt` by hand over SSH also works.
- While one user is being asked, other logins are told so and aren't asked.
- Graphical terminals usually aren't login shells, so run `sleepyboot prompt` there yourself.
- `auto` refuses to run from a temporary `go run` build, because the service needs the binary after the reboot. Install it first with `sudo make install`.
