package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/digitalocean/go-libvirt"
	"golang.org/x/term"
)

const (
	unitName   = "sleepyboot-prompt.service"
	unitPath   = "/etc/systemd/system/" + unitName
	hookPath   = "/etc/profile.d/sleepyboot.sh"
	socketPath = "/run/sleepyboot.sock"
	wakeGroup  = "libvirt"
)

// promptMsg is the first line on the boot socket: either the slept VMs to ask
// about (and the LUKS volumes that need a passphrase first), or the reason
// this user isn't asked.
type promptMsg struct {
	Error  string     `json:"error,omitempty"`
	VMs    []vmRecord `json:"vms"`
	Unlock []string   `json:"unlock,omitempty"`
}

// answerMsg is the user's reply: whether to wake, and a passphrase for each
// volume listed in promptMsg.Unlock.
type answerMsg struct {
	Wake        bool              `json:"wake"`
	Passphrases map[string]string `json:"passphrases,omitempty"`
}

// auto installs the boot prompt, sleeps every active VM and reboots. It
// refuses to reboot if any VM could not be slept, since rebooting would kill it.
func auto(l *libvirt.Libvirt, st *state, uri string) error {
	exe, err := installedExecutable()
	if err != nil {
		return err
	}
	if err := installBootPrompt(exe, uri, st.path); err != nil {
		return err
	}

	if err := sleepVMs(l, st, nil, stdReporter); err != nil {
		if errors.Is(err, errPartial) {
			err = errors.New("some VMs could not be slept (see above)")
		}
		return fmt.Errorf("not rebooting: %w; wake the slept ones with: sleepyboot wake", err)
	}
	if len(st.VMs) > 0 {
		fmt.Println("After the reboot, the first user to log in will be asked to wake them.")
	}
	fmt.Println("==> Rebooting")
	return systemctl("reboot")
}

// installedExecutable returns the absolute path of this binary, refusing
// temporary builds (go run) that won't exist after the reboot.
func installedExecutable() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	exe, err = filepath.EvalSymlinks(exe)
	if err != nil {
		return "", err
	}
	if strings.HasPrefix(exe, os.TempDir()+"/") || strings.Contains(exe, "/go-build") {
		return "", fmt.Errorf("%s is a temporary build; install sleepyboot (e.g. to /usr/local/bin) and run that", exe)
	}
	return exe, nil
}

// installBootPrompt writes the boot service and the login hook, then enables
// the service so it runs on the next boot.
func installBootPrompt(exe, uri, statePath string) error {
	unit, hook := bootFiles(exe, uri, statePath)
	if err := os.WriteFile(unitPath, []byte(unit), 0o644); err != nil {
		return err
	}
	if err := os.WriteFile(hookPath, []byte(hook), 0o644); err != nil {
		return err
	}
	if err := systemctl("daemon-reload"); err != nil {
		return err
	}
	return systemctl("enable", unitName)
}

// bootFiles renders the systemd unit that runs on-boot and the profile.d hook
// that runs prompt in interactive login shells.
func bootFiles(exe, uri, statePath string) (unit, hook string) {
	unit = fmt.Sprintf(`# Installed by sleepyboot auto. Waits for the first login after boot and asks
# that user whether to wake the VMs sleepyboot slept; disables itself after.
[Unit]
Description=Ask the first user to log in whether to wake VMs slept by sleepyboot
After=libvirtd.service virtqemud.service

[Service]
Type=exec
Environment=%s
ExecStart=%s -c %s on-boot

[Install]
WantedBy=multi-user.target
`, unitQuote("SLEEPYBOOT_STATE="+statePath, false), unitQuote(exe, true), unitQuote(uri, true))

	hook = fmt.Sprintf(`# Installed by sleepyboot auto. While %s is waiting, asks in an
# interactive local login shell whether to wake the VMs slept before the last
# reboot. Over SSH it only says how to wake them.
if [ -S %s ] && [ -t 0 ] && [ -t 1 ]; then
	if [ -n "$SSH_CONNECTION" ]; then
		echo "sleepyboot: VMs were slept before the last reboot and are still asleep." >&2
		echo "sleepyboot: run 'sudo sleepyboot wake' to unlock their storage and wake them." >&2
	else
		%s prompt
	fi
fi
`, unitName, socketPath, shQuote(exe))
	return unit, hook
}

// onBoot is run by the boot service. It waits for the first allowed user to
// answer the login prompt, then disables the service.
func onBoot(uri string) error {
	if os.Geteuid() != 0 {
		return errors.New("on-boot must run as root")
	}
	path, err := resolveStatePath()
	if err != nil {
		return err
	}
	if err := serve(socketPath, path, uri); err != nil {
		return err
	}
	return systemctl("disable", unitName)
}

// settleBootPrompt stops and disables the boot service if it is still
// waiting, once a manual wake has left nothing to ask about, and removes its
// socket so the login hook stops mentioning sleeping VMs.
func settleBootPrompt() {
	if exec.Command("systemctl", "is-active", "--quiet", unitName).Run() != nil {
		return
	}
	fmt.Println("==> Nothing left to wake; stopping " + unitName)
	if err := systemctl("disable", "--now", unitName); err != nil {
		stdReporter.warn("%v", err)
	}
	os.Remove(socketPath)
}

// serve listens on sockPath and hands each login's prompt to handleLogin. It
// returns once a user has answered, or right away if no VMs are recorded.
func serve(sockPath, statePath, uri string) error {
	st, err := loadState(statePath)
	if err != nil {
		return err
	}
	if len(st.VMs) == 0 {
		fmt.Println("No slept VMs recorded; nothing to ask.")
		return nil
	}

	os.Remove(sockPath) // left behind if a previous run was killed
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		return err
	}
	defer ln.Close() // also removes the socket, which turns the login hook off
	if err := os.Chmod(sockPath, 0o666); err != nil {
		return err
	}
	fmt.Printf("Waiting for the first user to log in (%d VM(s) to wake)\n", len(st.VMs))

	var busy sync.Mutex
	var once sync.Once
	done := make(chan struct{})
	acceptErr := make(chan error, 1)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				acceptErr <- err
				return
			}
			go func() {
				if handleLogin(c, &busy, statePath, uri) {
					once.Do(func() { close(done) })
				}
			}()
		}
	}()

	select {
	case <-done:
		return nil
	case err := <-acceptErr:
		return err
	}
}

// handleLogin asks one connected user whether to wake the VMs and acts on the
// answer. It reports whether the question is settled, so nobody else is asked.
func handleLogin(c net.Conn, busy *sync.Mutex, statePath, uri string) bool {
	defer c.Close()
	send := func(m promptMsg) {
		json.NewEncoder(c).Encode(m)
	}

	uid, err := peerUID(c)
	if err != nil {
		fmt.Printf("Rejected a connection: %v\n", err)
		return false
	}
	name, ok := allowedToWake(uid)
	if !ok {
		send(promptMsg{Error: fmt.Sprintf("VMs are waiting to be woken, but only root or %s group members can wake them", wakeGroup)})
		return false
	}
	if !busy.TryLock() {
		send(promptMsg{Error: "another user is already being asked whether to wake the VMs"})
		return false
	}
	defer busy.Unlock()

	st, err := loadState(statePath)
	if err != nil {
		send(promptMsg{Error: err.Error()})
		return false
	}
	send(promptMsg{VMs: st.VMs, Unlock: lockedVolumes(st.Volumes)})
	if len(st.VMs) == 0 {
		return true
	}

	line, err := bufio.NewReader(c).ReadBytes('\n')
	var answer answerMsg
	if err == nil {
		err = json.Unmarshal(line, &answer)
	}
	if err != nil {
		fmt.Printf("%s left without answering\n", name)
		return false
	}
	if !answer.Wake {
		fmt.Printf("%s chose to leave the VMs asleep\n", name)
		fmt.Fprintln(c, "Leaving the VMs asleep. Wake them later with: sudo sleepyboot wake")
		return true
	}

	fmt.Printf("%s chose to wake the VMs\n", name)
	out := io.MultiWriter(c, os.Stdout)
	r := reporter{out, out}
	err = wakeAll(statePath, uri, answer.Passphrases, r)
	if errors.Is(err, errPartial) {
		r.say("Some VMs did not wake; retry with: sudo sleepyboot wake")
		return true
	}
	if err != nil {
		// Wrong passphrase, lock held, libvirt down: keep asking.
		fmt.Fprintf(out, "error: %v\nRun `sleepyboot prompt` to try again.\n", err)
		return false
	}
	return true
}

// wakeAll opens a session, unlocks and mounts the recorded LUKS volumes with
// the given passphrases, then wakes every recorded VM.
func wakeAll(statePath, uri string, passphrases map[string]string, r reporter) error {
	st, l, closeSession, err := openSession(statePath, uri)
	if err != nil {
		return err
	}
	defer closeSession()
	pass := func(mapper string) io.Reader { return strings.NewReader(passphrases[mapper] + "\n") }
	if err := unlockVolumes(st.Volumes, pass, r); err != nil {
		return err
	}
	return wakeVMs(l, st, nil, r)
}

// peerUID returns the user ID of the process on the other end of a unix socket.
func peerUID(c net.Conn) (uint32, error) {
	uc, ok := c.(*net.UnixConn)
	if !ok {
		return 0, errors.New("not a unix socket")
	}
	raw, err := uc.SyscallConn()
	if err != nil {
		return 0, err
	}
	var cred *syscall.Ucred
	var credErr error
	if err := raw.Control(func(fd uintptr) {
		cred, credErr = syscall.GetsockoptUcred(int(fd), syscall.SOL_SOCKET, syscall.SO_PEERCRED)
	}); err != nil {
		return 0, err
	}
	if credErr != nil {
		return 0, credErr
	}
	return cred.Uid, nil
}

// allowedToWake reports the user's name and whether they may wake the VMs:
// root, or a member of the libvirt group (who can already manage VMs).
func allowedToWake(uid uint32) (string, bool) {
	u, err := user.LookupId(strconv.FormatUint(uint64(uid), 10))
	if err != nil {
		return fmt.Sprintf("uid %d", uid), false
	}
	if uid == 0 {
		return u.Username, true
	}
	g, err := user.LookupGroup(wakeGroup)
	if err != nil {
		return u.Username, false
	}
	gids, err := u.GroupIds()
	return u.Username, err == nil && slices.Contains(gids, g.Gid)
}

// promptUser is run by the login hook. If the boot service is waiting, it
// lists the slept VMs, asks whether to wake them and shows the result.
func promptUser(sockPath string, in io.Reader, out io.Writer) error {
	c, err := net.DialTimeout("unix", sockPath, 2*time.Second)
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ECONNREFUSED) {
		return nil // nothing is waiting
	}
	if err != nil {
		return err
	}
	defer c.Close()

	rd := bufio.NewReader(c)
	c.SetReadDeadline(time.Now().Add(5 * time.Second))
	line, err := rd.ReadBytes('\n')
	if err != nil {
		return fmt.Errorf("reading from %s: %w", sockPath, err)
	}
	c.SetReadDeadline(time.Time{})
	var msg promptMsg
	if err := json.Unmarshal(line, &msg); err != nil {
		return fmt.Errorf("reading from %s: %w", sockPath, err)
	}
	if msg.Error != "" {
		fmt.Fprintf(out, "sleepyboot: %s\n", msg.Error)
		return nil
	}
	if len(msg.VMs) == 0 {
		return nil
	}

	fmt.Fprintln(out, "sleepyboot: these VMs were slept before the reboot:")
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	for _, vm := range msg.VMs {
		fmt.Fprintf(w, "  %s\t%s\tslept %s\n", vm.Name, vm.State, vm.SleptAt)
	}
	w.Flush()
	fmt.Fprint(out, "Wake them now? [Y/n] ")

	lines := bufio.NewReader(in)
	answer, err := lines.ReadString('\n')
	if err != nil && answer == "" {
		fmt.Fprintln(out, "\nNo answer; you'll be asked again at the next login.")
		return nil
	}
	var reply answerMsg
	switch strings.ToLower(strings.TrimSpace(answer)) {
	case "", "y", "yes":
		reply.Wake = true
	case "n", "no":
	default:
		fmt.Fprintln(out, "Not a yes or no; you'll be asked again at the next login.")
		return nil
	}

	if reply.Wake && len(msg.Unlock) > 0 {
		reply.Passphrases = make(map[string]string, len(msg.Unlock))
		for _, mapper := range msg.Unlock {
			fmt.Fprintf(out, "Passphrase to unlock LUKS volume %s: ", mapper)
			p, err := readSecret(in, lines, out)
			if err != nil {
				fmt.Fprintln(out, "\nNo passphrase; you'll be asked again at the next login.")
				return nil
			}
			reply.Passphrases[mapper] = p
		}
	}
	if err := json.NewEncoder(c).Encode(reply); err != nil {
		return err
	}
	_, err = io.Copy(out, rd)
	return err
}

// readSecret reads one line without echoing it when in is a terminal, or from
// lines otherwise.
func readSecret(in io.Reader, lines *bufio.Reader, out io.Writer) (string, error) {
	if f, ok := in.(*os.File); ok && term.IsTerminal(int(f.Fd())) {
		b, err := term.ReadPassword(int(f.Fd()))
		fmt.Fprintln(out)
		return string(b), err
	}
	s, err := lines.ReadString('\n')
	if err != nil && s == "" {
		return "", err
	}
	return strings.TrimRight(s, "\r\n"), nil
}

// systemctl runs systemctl with args, passing its output through.
func systemctl(args ...string) error {
	cmd := exec.Command("systemctl", args...)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("systemctl %s: %w", strings.Join(args, " "), err)
	}
	return nil
}

// unitQuote double-quotes s for a systemd unit file, escaping specifiers and,
// on Exec lines, variable references.
func unitQuote(s string, exec bool) string {
	s = strings.NewReplacer(`\`, `\\`, `"`, `\"`, `%`, `%%`).Replace(s)
	if exec {
		s = strings.ReplaceAll(s, "$", "$$")
	}
	return `"` + s + `"`
}

// shQuote single-quotes s for a POSIX shell.
func shQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
