package linuxaudio

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ggstaxx/ggau/internal/driver"
	"github.com/jfreymuth/pulse/proto"
)

// errNoServer means that nothing answered at any address.
var errNoServer = errors.New("no PulseAudio server")

// errServerGone ends every use of a connection that broke. It counts as a
// device change because reopening is worthwhile: an open waits for the server.
var errServerGone = fmt.Errorf("%w: connection to the sound server lost", driver.ErrDeviceChanged)

const (
	pulseTimeout = 3 * time.Second
	// pulseMaxName keeps requests below the 1,024 bytes that proto can encode;
	// it panics on longer ones.
	pulseMaxName = 512

	defaultSink   = "@DEFAULT_SINK@"
	defaultSource = "@DEFAULT_SOURCE@"
)

// environ is what the search for a server depends on.
type environ struct {
	get      func(string) string
	uid      int
	hostname string
}

func hostEnv() environ {
	host, _ := os.Hostname()
	return environ{get: os.Getenv, uid: os.Getuid(), hostname: host}
}

type address struct{ network, addr string }

// pulseServers lists where a server may listen, in the order libpulse tries.
func pulseServers(e environ) []address {
	if s := e.get("PULSE_SERVER"); s != "" {
		return parseServers(s, e.hostname)
	}
	var dirs []string
	if d := e.get("PULSE_RUNTIME_PATH"); d != "" {
		dirs = append(dirs, d)
	}
	if d := e.get("XDG_RUNTIME_DIR"); d != "" {
		dirs = append(dirs, filepath.Join(d, "pulse"))
	} else {
		dirs = append(dirs, fmt.Sprintf("/run/user/%d/pulse", e.uid))
	}
	dirs = append(dirs, "/run/pulse") // a system-wide server
	var list []address
	for _, d := range dirs {
		list = append(list, address{"unix", filepath.Join(d, "native")})
	}
	return list
}

// parseServers reads a PulseAudio server string: addresses separated by spaces,
// each optionally limited to one host by a {hostname} prefix.
func parseServers(s, hostname string) []address {
	var list []address
	for f := range strings.FieldsSeq(s) {
		if rest, ok := strings.CutPrefix(f, "{"); ok {
			host, addr, ok := strings.Cut(rest, "}")
			if !ok || host != hostname {
				continue
			}
			f = addr
		}
		network := "tcp"
		if strings.HasPrefix(f, "/") {
			network = "unix"
		} else if p, addr, ok := strings.Cut(f, ":"); ok {
			switch p {
			case "unix", "tcp", "tcp4", "tcp6":
				network, f = p, addr
			}
		}
		if f == "" {
			continue
		}
		if network != "unix" {
			if _, _, err := net.SplitHostPort(f); err != nil {
				f = net.JoinHostPort(strings.Trim(f, "[]"), "4713")
			}
		}
		list = append(list, address{network, f})
	}
	return list
}

// pulseCookie is the shared secret that servers ask of clients they cannot
// identify otherwise. One that needs none accepts any.
func pulseCookie(e environ) []byte {
	home := e.get("HOME")
	config := cmp.Or(e.get("XDG_CONFIG_HOME"), filepath.Join(home, ".config"))
	for _, path := range []string{
		e.get("PULSE_COOKIE"), filepath.Join(config, "pulse/cookie"), filepath.Join(home, ".pulse-cookie"),
	} {
		if b, err := os.ReadFile(path); err == nil && len(b) == 256 {
			return b
		}
	}
	return make([]byte, 256)
}

// pulseConn is one connection to the server. proto.Client reports only a clean
// end of the connection and can block forever on a stuck server, so reads and
// writes go through this type, which notices both.
type pulseConn struct {
	*proto.Client
	nc   net.Conn
	name string // backend name
	// follows is whether the server moves streams on the default device when
	// the default changes.
	follows bool
	cookie  uint32 // identifies this run of the server
	gone    func() // called when the connection breaks

	once sync.Once
	err  error
	done chan struct{} // closed when the connection has ended
}

// dialPulse connects to the first server that answers. event gets the server's
// messages on the connection's reader goroutine, which must not make requests.
// gone is called when the connection breaks rather than being closed.
func dialPulse(ctx context.Context, servers []address, event func(any), gone func()) (*pulseConn, error) {
	err := errNoServer
	for _, a := range servers {
		var d net.Dialer
		dctx, cancel := context.WithTimeout(ctx, pulseTimeout)
		nc, derr := d.DialContext(dctx, a.network, a.addr)
		cancel()
		if derr != nil {
			continue
		}
		c := &pulseConn{Client: new(proto.Client), nc: nc, gone: gone, done: make(chan struct{})}
		stop := context.AfterFunc(ctx, func() { c.fail(driver.ErrClosed) })
		herr := c.handshake(event)
		if !stop() {
			return nil, context.Cause(ctx)
		}
		if herr == nil {
			return c, nil
		}
		c.fail(herr)
		if !errors.Is(herr, errServerGone) {
			err = herr // it answered, and refused
		}
	}
	return nil, err
}

func (c *pulseConn) handshake(event func(any)) error {
	c.Callback = event
	c.SetTimeout(pulseTimeout)
	c.Open(c)
	var auth proto.AuthReply
	if err := c.request(&proto.Auth{Version: c.Version(), Cookie: pulseCookie(hostEnv())}, &auth); err != nil {
		return err
	}
	c.SetVersion(auth.Version)
	app := appName()
	props := proto.PropList{
		"application.name":           proto.PropListString(app),
		"application.process.id":     proto.PropListString(strconv.Itoa(os.Getpid())),
		"application.process.binary": proto.PropListString(app),
	}
	if err := c.request(&proto.SetClientName{Props: props}, &proto.SetClientNameReply{}); err != nil {
		return err
	}
	var info proto.GetServerInfoReply
	if err := c.request(&proto.GetServerInfo{}, &info); err != nil {
		return err
	}
	c.name, c.follows = serverTraits(info.PackageName, info.PackageVersion)
	c.cookie = info.Cookie
	return nil
}

// serverTraits tells PipeWire from PulseAudio, and whether the server moves
// streams along with the default device: PulseAudio does since version 14, and
// in 13.99, which led up to it.
func serverTraits(pkg, version string) (name string, follows bool) {
	if strings.Contains(pkg, "PipeWire") {
		return "pipewire", true
	}
	major, _, _ := strings.Cut(version, ".")
	n, _ := strconv.Atoi(major)
	return "pulseaudio", n >= 14 || strings.HasPrefix(version, "13.99")
}

func appName() string {
	name := "ggau"
	if exe, err := os.Executable(); err == nil {
		name = filepath.Base(exe)
	}
	return strings.ToValidUTF8(name[:min(len(name), 64)], "")
}

func (c *pulseConn) Read(p []byte) (int, error) {
	n, err := c.nc.Read(p)
	if err != nil {
		c.fail(fmt.Errorf("%w: %w", errServerGone, err))
	}
	return n, err
}

func (c *pulseConn) Write(p []byte) (int, error) {
	c.nc.SetWriteDeadline(time.Now().Add(pulseTimeout))
	n, err := c.nc.Write(p)
	if err != nil {
		c.fail(fmt.Errorf("%w: %w", errServerGone, err))
	}
	return n, err
}

// fail ends the connection. The first reason given stays.
func (c *pulseConn) fail(err error) {
	c.once.Do(func() {
		c.err = err
		if errors.Is(err, errServerGone) {
			c.gone()
		}
		close(c.done)
		c.nc.Close()
	})
}

// request sends req and waits for the reply. A failure that is not the
// server's answer, such as a timeout, ends the connection.
func (c *pulseConn) request(req proto.RequestArgs, rpl proto.Reply) error {
	err := c.Request(req, rpl)
	if err == nil {
		return nil
	}
	if perr, ok := errors.AsType[proto.Error](err); ok {
		return pulseError(perr)
	}
	c.fail(fmt.Errorf("%w: %w", errServerGone, err))
	<-c.done
	return c.err
}

func pulseError(err proto.Error) error {
	var kind error
	switch err {
	case proto.ErrNoSuchEntity:
		kind = driver.ErrNoDevice
	case proto.ErrAccessDenied, proto.ErrNoAuthenticationKey:
		kind = driver.ErrPermission
	case proto.ErrDeviceOrResourceBusy:
		kind = driver.ErrBusy
	case proto.ErrNotSupported, proto.ErrUnknownCommand, proto.ErrMissingImplementation:
		kind = driver.ErrUnsupported
	default:
		return err
	}
	return fmt.Errorf("%w: %w", kind, err)
}
