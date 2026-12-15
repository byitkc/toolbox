package main

import (
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strings"

	"github.com/digitalocean/go-libvirt"
)

// volume is a LUKS-encrypted filesystem that VM disks live on. Sleep records
// it so wake can unlock and mount it again after a reboot.
type volume struct {
	Mapper   string `json:"mapper"`    // dm-crypt mapping name, e.g. "vms"
	LUKSUUID string `json:"luks_uuid"` // UUID of the LUKS container (device names change across boots)
	Source   string `json:"source"`    // device to mount, e.g. /dev/mapper/vms
	Target   string `json:"target"`    // mount point
	FSType   string `json:"fstype"`
	Options  string `json:"options"`
}

// luksVolumes returns the LUKS volumes holding the file-backed disks of d.
func luksVolumes(l *libvirt.Libvirt, d libvirt.Domain) ([]volume, error) {
	desc, err := l.DomainGetXMLDesc(d, 0)
	if err != nil {
		return nil, err
	}
	var dom struct {
		Disks []struct {
			Source struct {
				File string `xml:"file,attr"`
			} `xml:"source"`
		} `xml:"devices>disk"`
	}
	if err := xml.Unmarshal([]byte(desc), &dom); err != nil {
		return nil, err
	}

	var vols []volume
	for _, disk := range dom.Disks {
		if disk.Source.File == "" {
			continue
		}
		v, err := luksVolumeFor(disk.Source.File)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", disk.Source.File, err)
		}
		if v != nil && !v.in(vols) {
			vols = append(vols, *v)
		}
	}
	return vols, nil
}

// luksVolumeFor returns the LUKS volume whose filesystem holds path, or nil if
// that filesystem isn't on LUKS.
func luksVolumeFor(path string) (*volume, error) {
	out, err := exec.Command("findmnt", "-J", "-o", "SOURCE,TARGET,FSTYPE,OPTIONS", "-T", path).Output()
	if err != nil {
		return nil, fmt.Errorf("findmnt: %w", err)
	}
	var fm struct {
		Filesystems []struct{ Source, Target, Fstype, Options string }
	}
	if err := json.Unmarshal(out, &fm); err != nil || len(fm.Filesystems) == 0 {
		return nil, fmt.Errorf("findmnt: unexpected output %q", out)
	}
	mnt := fm.Filesystems[0]
	source, _, _ := strings.Cut(mnt.Source, "[") // btrfs shows /dev/mapper/x[/subvol]
	if !strings.HasPrefix(source, "/dev/") {
		return nil, nil
	}

	// lsblk -s walks from the mounted device down to the disks it sits on.
	out, err = exec.Command("lsblk", "-J", "-s", "-o", "NAME,TYPE,FSTYPE,UUID", source).Output()
	if err != nil {
		return nil, fmt.Errorf("lsblk: %w", err)
	}
	var tree struct{ Blockdevices []blockdev }
	if err := json.Unmarshal(out, &tree); err != nil {
		return nil, fmt.Errorf("lsblk: %w", err)
	}
	mapper, luksUUID := findLUKS(tree.Blockdevices)
	if mapper == "" {
		return nil, nil
	}
	return &volume{
		Mapper:   mapper,
		LUKSUUID: luksUUID,
		Source:   source,
		Target:   mnt.Target,
		FSType:   mnt.Fstype,
		Options:  mnt.Options,
	}, nil
}

// blockdev is one node of `lsblk -J -s` output; Children are the devices it
// sits on.
type blockdev struct {
	Name, Type, Fstype, UUID string
	Children                 []blockdev
}

// findLUKS returns the name of the first dm-crypt mapping in the tree that is
// backed by a LUKS container, and that container's UUID.
func findLUKS(devs []blockdev) (mapper, luksUUID string) {
	for _, d := range devs {
		if d.Type == "crypt" {
			for _, c := range d.Children {
				if c.Fstype == "crypto_LUKS" {
					return d.Name, c.UUID
				}
			}
		}
		if m, u := findLUKS(d.Children); m != "" {
			return m, u
		}
	}
	return "", ""
}

// in reports whether vols already has v's mapping and mount point.
func (v volume) in(vols []volume) bool {
	return slices.ContainsFunc(vols, func(x volume) bool {
		return x.Mapper == v.Mapper && x.Target == v.Target
	})
}

// isMounted reports whether something is mounted on target.
func isMounted(target string) bool {
	return exec.Command("mountpoint", "-q", target).Run() == nil
}

// isOpen reports whether the dm-crypt mapping already exists.
func isOpen(mapper string) bool {
	_, err := os.Stat("/dev/mapper/" + mapper)
	return err == nil
}

// lockedVolumes returns the mapping names of unmounted volumes that still
// need a passphrase.
func lockedVolumes(vols []volume) []string {
	var names []string
	for _, v := range vols {
		if !isMounted(v.Target) && !isOpen(v.Mapper) && !slices.Contains(names, v.Mapper) {
			names = append(names, v.Mapper)
		}
	}
	return names
}

// unlockVolumes opens and mounts each volume that isn't mounted yet.
// passphrase returns what cryptsetup should read the passphrase from.
func unlockVolumes(vols []volume, passphrase func(mapper string) io.Reader, r reporter) error {
	for _, v := range vols {
		if isMounted(v.Target) {
			continue
		}
		if !isOpen(v.Mapper) {
			r.say("==> Unlocking %s", v.Mapper)
			cmd := exec.Command("cryptsetup", "open", "UUID="+v.LUKSUUID, v.Mapper)
			cmd.Stdin, cmd.Stdout, cmd.Stderr = passphrase(v.Mapper), r.out, r.err
			if err := cmd.Run(); err != nil {
				return fmt.Errorf("unlocking %s: %w", v.Mapper, err)
			}
			// Let udev create any devices inside the container (e.g. LVM).
			exec.Command("udevadm", "settle").Run()
		}
		r.say("==> Mounting %s on %s", v.Source, v.Target)
		cmd := exec.Command("mount", "-t", v.FSType, "-o", v.Options, v.Source, v.Target)
		cmd.Stdout, cmd.Stderr = r.out, r.err
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("mounting %s on %s: %w", v.Source, v.Target, err)
		}
	}
	return nil
}
