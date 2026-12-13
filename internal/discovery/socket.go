package discovery

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"syscall"
	"time"

	"golang.org/x/net/ipv4"
)

const mdnsPort = 5353

var group = netip.AddrPortFrom(netip.AddrFrom4([4]byte{224, 0, 0, 251}), mdnsPort)

// socket shares port 5353 with the system's own service. It's IPv4 only, as
// is what it announces: every home network has that, and requests from
// public IPv6 addresses would be refused (spec §8.1).
type socket struct {
	*net.UDPConn
	multi *ipv4.PacketConn // the same, for what has to do with multicast
}

// listen opens the socket.
//
// net.ListenMulticastUDP isn't enough: it doesn't send to programs on the
// same computer, and takes messages from Avahi that are for that alone.
func listen() (*socket, error) {
	syscall.ForkLock.RLock() // or an ffmpeg that starts right now gets it as well
	fd, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_DGRAM, 0)
	if err == nil {
		syscall.CloseOnExec(fd)
	}
	syscall.ForkLock.RUnlock()
	if err != nil {
		return nil, os.NewSyscallError("socket", err)
	}
	f := os.NewFile(uintptr(fd), "mdns")
	defer f.Close() // FilePacketConn has its own
	for _, o := range shared {
		if err := syscall.SetsockoptInt(fd, syscall.SOL_SOCKET, o, 1); err != nil {
			return nil, os.NewSyscallError("setsockopt", err)
		}
	}
	if err := syscall.Bind(fd, &syscall.SockaddrInet4{Port: mdnsPort, Addr: bindTo.As4()}); err != nil {
		return nil, fmt.Errorf("port %d: %w", mdnsPort, os.NewSyscallError("bind", err))
	}
	c, err := net.FilePacketConn(f)
	if err != nil {
		return nil, err
	}
	s := &socket{c.(*net.UDPConn), ipv4.NewPacketConn(c)}
	// Some take only what comes from this far away: from neighbours.
	if err := errors.Join(s.multi.SetTTL(255), s.multi.SetMulticastTTL(255), s.multi.SetControlMessage(ipv4.FlagInterface, true)); err != nil {
		s.Close()
		return nil, err
	}
	return s, nil
}

// links are the networks with their IPv4 addresses. A VPN isn't one, and
// this computer alone neither.
func (s *socket) links() ([]link, error) {
	interfaces, err := net.Interfaces()
	if err != nil {
		return nil, err
	}
	var links []link
	for _, i := range interfaces {
		if i.Flags&net.FlagUp == 0 || i.Flags&net.FlagMulticast == 0 || i.Flags&(net.FlagLoopback|net.FlagPointToPoint) != 0 {
			continue
		}
		addrs, err := i.Addrs()
		if err != nil {
			continue // it has just gone
		}
		l := link{name: i.Name, index: i.Index}
		for _, a := range addrs {
			n, ok := a.(*net.IPNet)
			if !ok {
				continue
			}
			ip, _ := netip.AddrFromSlice(n.IP)
			ip = ip.Unmap()
			bits, _ := n.Mask.Size()
			if ip.Is4() {
				l.addrs = append(l.addrs, netip.PrefixFrom(ip, bits))
			}
		}
		links = append(links, l)
	}
	return links, nil
}

func (l link) netInterface() *net.Interface { return &net.Interface{Index: l.index, Name: l.name} }

func (s *socket) join(l link) error {
	return s.multi.JoinGroup(l.netInterface(), net.UDPAddrFromAddrPort(group))
}

func (s *socket) leave(l link) error {
	return s.multi.LeaveGroup(l.netInterface(), net.UDPAddrFromAddrPort(group))
}

func (s *socket) multicast(l link, b []byte) error {
	if err := s.multi.SetMulticastInterface(l.netInterface()); err != nil {
		return err
	}
	return s.send(l, group, b)
}

func (s *socket) send(l link, to netip.AddrPort, b []byte) error {
	// Writing hardly ever waits, but the recorder must stop even then.
	if err := s.SetWriteDeadline(time.Now().Add(time.Second)); err != nil {
		return err
	}
	_, err := s.multi.WriteTo(b, &ipv4.ControlMessage{IfIndex: l.index}, net.UDPAddrFromAddrPort(to))
	return err
}

func (s *socket) receive(b []byte) (size, index int, from netip.AddrPort, err error) {
	size, about, addr, err := s.multi.ReadFrom(b)
	if err != nil {
		return 0, 0, from, err
	}
	if about != nil {
		index = about.IfIndex
	}
	return size, index, addr.(*net.UDPAddr).AddrPort(), nil
}
