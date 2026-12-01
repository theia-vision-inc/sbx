package local

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const monitorTimeout = 3 * time.Second

// host is how QEMU runs a guest on one operating system and architecture.
type host struct {
	arch    string
	binary  string
	machine string
	console string
}

func hostFor(goos, goarch string) (host, bool) {
	switch goos + "/" + goarch {
	case "darwin/arm64":
		return host{arch: "arm64", binary: "qemu-system-aarch64", machine: "virt,accel=hvf", console: "ttyAMA0"}, true
	case "linux/arm64":
		return host{arch: "arm64", binary: "qemu-system-aarch64", machine: "virt,accel=kvm", console: "ttyAMA0"}, true
	case "linux/amd64":
		return host{arch: "amd64", binary: "qemu-system-x86_64", machine: "q35,accel=kvm", console: "ttyS0"}, true
	}
	return host{}, false
}

func escape(path string) string { return strings.ReplaceAll(path, ",", ",,") }

func (h host) command(cfg Config, id, dir, golden string, forward int) []string {
	return []string{
		h.binary,
		"-name", "guest=" + owner(id),
		"-machine", h.machine, "-cpu", "host", "-m", strconv.Itoa(cfg.MemoryMiB), "-smp", strconv.Itoa(cfg.CPUs),
		"-nodefaults", "-display", "none", "-monitor", "none", "-no-reboot", "-daemonize",
		"-serial", "file:" + filepath.Join(dir, "serial.log"),
		"-qmp", "unix:" + escape(filepath.Join(dir, "qmp.sock")) + ",server=on,wait=off",
		"-chardev", "socket,id=qga,path=" + escape(filepath.Join(dir, "qga.sock")) + ",server=on,wait=off",
		"-device", "virtio-serial-pci",
		"-device", "virtserialport,chardev=qga,name=org.qemu.guest_agent.0",
		"-kernel", filepath.Join(golden, "kernel"),
		"-initrd", filepath.Join(golden, "initrd"),
		"-append", "root=/dev/vda rw rootwait console=" + h.console,
		"-drive", "file=" + escape(filepath.Join(dir, "root.qcow2")) + ",format=qcow2,if=none,id=root",
		"-device", "virtio-blk-pci,drive=root",
		"-drive", "file=fat:ro:" + escape(filepath.Join(dir, "launch")) + ",format=raw,if=none,readonly=on,id=launch",
		"-device", "virtio-blk-pci,drive=launch",
		"-netdev", "user,id=net0,ipv6=off,hostfwd=tcp:127.0.0.1:" + strconv.Itoa(forward) + "-:" + strconv.Itoa(agentPort),
		"-device", "virtio-net-pci,netdev=net0",
	}
}

func owner(id string) string { return "sbx:" + id }

// qmpError is a command QEMU or its guest agent refused, with its error class.
type qmpError struct {
	Class string `json:"class"`
	Desc  string `json:"desc"`
}

func (e *qmpError) Error() string { return e.Class + ": " + e.Desc }

// errStopped is a sandbox whose QEMU monitor socket is gone or refuses connections.
var errStopped = errors.New("QEMU is not running")

// monitor is one conversation with a QMP monitor or a QEMU guest agent: JSON commands, one reply each.
type monitor struct {
	conn net.Conn
	dec  *json.Decoder
}

func dial(ctx context.Context, path string) (*monitor, error) {
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", path)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ECONNREFUSED) {
		return nil, errStopped
	}
	if err != nil {
		return nil, err
	}
	deadline := time.Now().Add(monitorTimeout)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	if err := conn.SetDeadline(deadline); err != nil {
		conn.Close()
		return nil, err
	}
	return &monitor{conn: conn, dec: json.NewDecoder(conn)}, nil
}

func dialQMP(ctx context.Context, path string) (*monitor, error) {
	m, err := dial(ctx, path)
	if err != nil {
		return nil, err
	}
	var greeting map[string]json.RawMessage
	if err := m.dec.Decode(&greeting); err != nil {
		m.conn.Close()
		return nil, err
	}
	if _, ok := greeting["QMP"]; !ok {
		m.conn.Close()
		return nil, errors.New("QEMU monitor sent no QMP greeting")
	}
	if err := m.execute("qmp_capabilities", nil, nil); err != nil {
		m.conn.Close()
		return nil, err
	}
	return m, nil
}

func (m *monitor) execute(command string, args, out any) error {
	request := map[string]any{"execute": command}
	if args != nil {
		request["arguments"] = args
	}
	if err := json.NewEncoder(m.conn).Encode(request); err != nil {
		return err
	}
	for {
		var reply struct {
			Return json.RawMessage `json:"return"`
			Error  *qmpError       `json:"error"`
			Event  string          `json:"event"`
		}
		if err := m.dec.Decode(&reply); err != nil {
			return err
		}
		switch {
		case reply.Error != nil:
			return reply.Error
		case reply.Return != nil && out != nil:
			return json.Unmarshal(reply.Return, out)
		case reply.Return != nil:
			return nil
		}
	}
}

func (m *monitor) quit() error {
	if err := m.execute("quit", nil, nil); err != nil {
		return err
	}
	_, err := io.Copy(io.Discard, m.conn)
	return err
}

func (m *monitor) close() { m.conn.Close() }
