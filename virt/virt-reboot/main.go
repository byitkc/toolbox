// Command virt-reboot sleeps running KVM (libvirt) VMs before a host reboot
// and wakes them afterwards.
//
// Sleep managed-saves each VM: its memory is written to disk and the VM stops,
// so it survives a host reboot. Wake starts the VM again, which resumes it
// from that image in the state it was saved in (running or paused). Slept VMs
// are recorded in a JSON state file until they are awake again.
package main

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/digitalocean/go-libvirt"
)

const defaultStateFile = "/root/.local/state/toolbox/virt-reboot-scripts.json"

const usage = `Sleep running KVM (libvirt) VMs before a host reboot and wake them afterwards.

Usage:
  virt-reboot [-c URI] sleep [VM...]   save running/paused VMs to disk (default: all of them)
  virt-reboot [-c URI] wake [VM...]    resume VMs recorded by sleep (default: all recorded)
  virt-reboot [-c URI] status          show recorded VMs and their current state

Options:
  -c URI   libvirt URI (default: $LIBVIRT_DEFAULT_URI or qemu:///system)
  -h       show this help

Slept VMs are recorded in ` + defaultStateFile + `
(override with $VIRT_REBOOT_STATE). A VM leaves the list once it is awake, so
running sleep twice adds to the list instead of replacing it.
`

// errPartial means some VMs failed; the details were already printed.
var errPartial = errors.New("some VMs could not be processed")

type vmRecord struct {
	Name    string `json:"name"`
	UUID    string `json:"uuid"`
	State   string `json:"state"`
	SleptAt string `json:"slept_at"`
}

type state struct {
	path string
	VMs  []vmRecord `json:"vms"`
}

// main parses the global flags and subcommand, then runs it. It exits 2 on bad
// usage and 1 if the command failed.
func main() {
	flags := flag.NewFlagSet("virt-reboot", flag.ContinueOnError)
	flags.Usage = func() {} // printed below, to stdout for -h and stderr otherwise
	uri := flags.String("c", envOr("LIBVIRT_DEFAULT_URI", "qemu:///system"), "libvirt URI")
	if err := flags.Parse(os.Args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Print(usage)
			os.Exit(0)
		}
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}

	args := flags.Args()
	if len(args) == 0 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	cmd, names := args[0], args[1:]
	switch cmd {
	case "sleep", "wake":
	case "status":
		if len(names) > 0 {
			fmt.Fprintln(os.Stderr, "error: status takes no arguments")
			os.Exit(2)
		}
	default:
		fmt.Fprintf(os.Stderr, "error: unknown command: %s\n", cmd)
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}

	if err := run(cmd, names, *uri); err != nil {
		if !errors.Is(err, errPartial) {
			fmt.Fprintf(os.Stderr, "error: %v\n", err)
		}
		os.Exit(1)
	}
}

// run takes the state file lock, loads the recorded VMs and connects to
// libvirt, then dispatches to the requested subcommand.
func run(cmd string, names []string, uri string) error {
	statePath := os.Getenv("VIRT_REBOOT_STATE")
	if statePath == "" {
		if os.Geteuid() != 0 {
			return fmt.Errorf("must run as root (state is kept in %s)", defaultStateFile)
		}
		statePath = defaultStateFile
	}
	if err := os.MkdirAll(filepath.Dir(statePath), 0o755); err != nil {
		return err
	}
	unlock, err := lock(statePath + ".lock")
	if err != nil {
		return err
	}
	defer unlock()

	st, err := loadState(statePath)
	if err != nil {
		return err
	}

	u, err := url.Parse(uri)
	if err != nil {
		return fmt.Errorf("invalid libvirt URI %q: %w", uri, err)
	}
	l, err := libvirt.ConnectToURI(u)
	if err != nil {
		return fmt.Errorf("cannot connect to %s: %w", uri, err)
	}
	defer l.Disconnect()

	switch cmd {
	case "sleep":
		return sleepVMs(l, st, names)
	case "wake":
		return wakeVMs(l, st, names)
	default:
		return status(l, st)
	}
}

// sleepVMs managed-saves the named VMs, or every active VM when no names are
// given, and records each one in the state file as soon as it is saved.
func sleepVMs(l *libvirt.Libvirt, st *state, names []string) error {
	var doms []libvirt.Domain
	failed := false
	if len(names) == 0 {
		all, _, err := l.ConnectListAllDomains(1, libvirt.ConnectListDomainsActive)
		if err != nil {
			return fmt.Errorf("listing domains: %w", err)
		}
		slices.SortFunc(all, func(a, b libvirt.Domain) int { return strings.Compare(a.Name, b.Name) })
		doms = all
	} else {
		for _, name := range names {
			d, err := l.DomainLookupByName(name)
			if err != nil {
				warn("%s: %v", name, err)
				failed = true
				continue
			}
			doms = append(doms, d)
		}
	}

	count := 0
	for _, d := range doms {
		s, _, err := l.DomainGetState(d, 0)
		if err != nil {
			warn("%s: %v", d.Name, err)
			failed = true
			continue
		}
		ds := libvirt.DomainState(s)
		if ds != libvirt.DomainRunning && ds != libvirt.DomainPaused {
			fmt.Printf("Skipping %s: %s\n", d.Name, stateName(ds))
			continue
		}
		persistent, err := l.DomainIsPersistent(d)
		if err != nil {
			warn("%s: %v", d.Name, err)
			failed = true
			continue
		}
		if persistent != 1 {
			warn("skipping %s: transient domains can't be managed-saved", d.Name)
			failed = true
			continue
		}

		fmt.Printf("==> Sleeping %s (%s)\n", d.Name, stateName(ds))
		if err := l.DomainManagedSave(d, 0); err != nil {
			warn("failed to sleep %s: %v", d.Name, err)
			failed = true
			continue
		}
		id := formatUUID(d.UUID)
		st.forget(id)
		st.VMs = append(st.VMs, vmRecord{
			Name:    d.Name,
			UUID:    id,
			State:   stateName(ds),
			SleptAt: time.Now().Format(time.RFC3339),
		})
		if err := st.save(); err != nil {
			return fmt.Errorf("%w; %s is saved, wake it with: virsh start %s", err, d.Name, d.Name)
		}
		count++
	}

	fmt.Printf("Slept %d VM(s); recorded in %s\n", count, st.path)
	if failed {
		return errPartial
	}
	return nil
}

// wakeVMs starts the recorded VMs (or only the named ones), resuming them from
// their saved images. VMs that are awake or gone are dropped from the list.
func wakeVMs(l *libvirt.Libvirt, st *state, names []string) error {
	failed := false
	seen := make(map[string]bool, len(names))
	count := 0

	// Iterate over a copy: forget() rewrites st.VMs.
	for _, vm := range slices.Clone(st.VMs) {
		if len(names) > 0 {
			switch {
			case slices.Contains(names, vm.Name):
				seen[vm.Name] = true
			case slices.Contains(names, vm.UUID):
				seen[vm.UUID] = true
			default:
				continue
			}
		}

		id, err := parseUUID(vm.UUID)
		if err != nil {
			warn("%s: bad UUID %q in state file; removing it from the list", vm.Name, vm.UUID)
			if err := st.forgetAndSave(vm.UUID); err != nil {
				return err
			}
			continue
		}
		d, err := l.DomainLookupByUUID(id)
		if libvirt.IsNotFound(err) {
			warn("%s (%s) no longer exists; removing it from the list", vm.Name, vm.UUID)
			if err := st.forgetAndSave(vm.UUID); err != nil {
				return err
			}
			continue
		}
		if err != nil {
			warn("%s: %v", vm.Name, err)
			failed = true
			continue
		}
		s, _, err := l.DomainGetState(d, 0)
		if err != nil {
			warn("%s: %v", vm.Name, err)
			failed = true
			continue
		}

		switch ds := libvirt.DomainState(s); ds {
		case libvirt.DomainShutoff:
			saved, err := l.DomainHasManagedSaveImage(d, 0)
			if err != nil {
				warn("%s: %v", vm.Name, err)
				failed = true
				continue
			}
			if saved == 1 {
				fmt.Printf("==> Waking %s (%s)\n", vm.Name, vm.State)
			} else {
				warn("%s has no saved image; booting it fresh", vm.Name)
			}
			if err := l.DomainCreate(d); err != nil {
				warn("failed to wake %s: %v", vm.Name, err)
				failed = true
				continue
			}
			if err := st.forgetAndSave(vm.UUID); err != nil {
				return err
			}
			count++
		case libvirt.DomainRunning, libvirt.DomainPaused:
			fmt.Printf("%s is already %s\n", vm.Name, stateName(ds))
			if err := st.forgetAndSave(vm.UUID); err != nil {
				return err
			}
		default:
			warn("%s is %s; leaving it in the list", vm.Name, stateName(ds))
			failed = true
		}
	}

	for _, name := range names {
		if !seen[name] {
			warn("%s is not in the slept list", name)
			failed = true
		}
	}

	fmt.Printf("Woke %d VM(s)\n", count)
	if failed {
		return errPartial
	}
	return nil
}

// status prints each recorded VM with the state it was saved in, its current
// state, and when it was slept.
func status(l *libvirt.Libvirt, st *state) error {
	fmt.Printf("State file: %s\n", st.path)
	if len(st.VMs) == 0 {
		fmt.Println("No slept VMs recorded.")
		return nil
	}

	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "NAME\tSAVED-AS\tCURRENT\tSLEPT-AT")
	for _, vm := range st.VMs {
		current := "missing"
		if id, err := parseUUID(vm.UUID); err == nil {
			if d, err := l.DomainLookupByUUID(id); err == nil {
				if s, _, err := l.DomainGetState(d, 0); err == nil {
					current = stateName(libvirt.DomainState(s))
				}
			}
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", vm.Name, vm.State, current, vm.SleptAt)
	}
	return w.Flush()
}

// loadState reads the state file at path. A missing or empty file yields an
// empty state.
func loadState(path string) (*state, error) {
	st := &state{path: path}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) || (err == nil && len(data) == 0) {
		return st, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(data, st); err != nil {
		return nil, fmt.Errorf("reading %s: %w", path, err)
	}
	return st, nil
}

// forget removes the VM with the given UUID from the in-memory list.
func (st *state) forget(uuid string) {
	st.VMs = slices.DeleteFunc(st.VMs, func(vm vmRecord) bool { return vm.UUID == uuid })
}

// forgetAndSave removes the VM with the given UUID and writes the state file.
func (st *state) forgetAndSave(uuid string) error {
	st.forget(uuid)
	return st.save()
}

// save replaces the state file atomically and syncs it, since the host is
// usually about to reboot.
func (st *state) save() error {
	if st.VMs == nil {
		st.VMs = []vmRecord{}
	}
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(st.path), filepath.Base(st.path)+".*")
	if err != nil {
		return fmt.Errorf("updating %s: %w", st.path, err)
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(append(data, '\n'))
	if err == nil {
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp.Name(), st.path)
	}
	if err != nil {
		return fmt.Errorf("updating %s: %w", st.path, err)
	}
	return nil
}

// lock takes an exclusive, non-blocking flock so two runs can't race on the
// state file. The lock is released when the process exits.
func lock(path string) (func(), error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, fmt.Errorf("another virt-reboot run holds %s", path)
		}
		return nil, fmt.Errorf("locking %s: %w", path, err)
	}
	return func() { f.Close() }, nil
}

// stateName converts a libvirt domain state to the name virsh shows for it,
// such as "running" or "shut off".
func stateName(s libvirt.DomainState) string {
	switch s {
	case libvirt.DomainRunning:
		return "running"
	case libvirt.DomainBlocked:
		return "idle"
	case libvirt.DomainPaused:
		return "paused"
	case libvirt.DomainShutdown:
		return "in shutdown"
	case libvirt.DomainShutoff:
		return "shut off"
	case libvirt.DomainCrashed:
		return "crashed"
	case libvirt.DomainPmsuspended:
		return "pmsuspended"
	default:
		return "no state"
	}
}

// formatUUID renders a raw libvirt UUID in the standard dashed hex form.
func formatUUID(u libvirt.UUID) string {
	return fmt.Sprintf("%x-%x-%x-%x-%x", u[0:4], u[4:6], u[6:8], u[8:10], u[10:16])
}

// parseUUID parses a dashed (or plain) hex UUID string into a libvirt UUID.
func parseUUID(s string) (libvirt.UUID, error) {
	var u libvirt.UUID
	b, err := hex.DecodeString(strings.ReplaceAll(s, "-", ""))
	if err != nil {
		return u, err
	}
	if len(b) != len(u) {
		return u, fmt.Errorf("want %d bytes, got %d", len(u), len(b))
	}
	copy(u[:], b)
	return u, nil
}

// warn prints a formatted warning to stderr.
func warn(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "warning: "+format+"\n", args...)
}

// envOr returns the environment variable key, or def when it is unset or empty.
func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
