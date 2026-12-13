package discovery

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"runtime"
	"syscall"

	"fibre-recorder/internal/netaddr"
)

const mdnsPort = 5353

var group = netip.AddrPortFrom(netip.AddrFrom4([4]byte{224, 0, 0, 251}), mdnsPort)

// socket shares port 5353 with the system's own service. It's IPv4 only, as
// is what it announces: every home network has that, and requests from
// public IPv6 addresses would be refused (spec §8.1).
type socket struct {
	*net.UDPConn
	raw  syscall.RawConn
	only netip.Addr
}

// listen opens the socket. If only isn't zero, there are no networks but the
// one with that address.
//
// net.ListenMulticastUDP isn't enough: it doesn't send to programs on the
// same computer, and takes messages from Avahi that are for that alone.
func listen(only netip.Addr) (*socket, error) {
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
	for _, o := range append(shared, [3]int{syscall.IPPROTO_IP, syscall.IP_MULTICAST_TTL, 255}, [3]int{syscall.IPPROTO_IP, syscall.IP_TTL, 255}) {
		if err := syscall.SetsockoptInt(fd, o[0], o[1], o[2]); err != nil {
			return nil, os.NewSyscallError("setsockopt", err)
		}
	}
	addr := syscall.SockaddrInet4{Port: mdnsPort}
	if runtime.GOOS != "darwin" { // macOS can't send from such a socket
		addr.Addr = group.Addr().As4()
	}
	if err := syscall.Bind(fd, &addr); err != nil {
		return nil, fmt.Errorf("port %d: %w", mdnsPort, os.NewSyscallError("bind", err))
	}
	c, err := net.FilePacketConn(f)
	if err != nil {
		return nil, err
	}
	u := c.(*net.UDPConn)
	raw, err := u.SyscallConn()
	if err != nil {
		u.Close()
		return nil, err
	}
	return &socket{u, raw, only}, nil
}

// links are the networks on which the recorder can be reached.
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
		l := link{name: i.Name}
		for _, a := range addrs {
			n, ok := a.(*net.IPNet)
			if !ok {
				continue
			}
			ip, _ := netip.AddrFromSlice(n.IP)
			ip = ip.Unmap()
			bits, _ := n.Mask.Size()
			if ip.Is4() && (netaddr.IsPrivate(ip) || ip.IsLinkLocalUnicast()) && (!s.only.IsValid() || s.only == ip) {
				l.addrs = append(l.addrs, netip.PrefixFrom(ip, bits))
			}
		}
		if len(l.addrs) > 0 {
			links = append(links, l)
		}
	}
	return links, nil
}

// control sets an option of the socket.
func (s *socket) control(set func(fd int) error) error {
	var err error
	if e := s.raw.Control(func(fd uintptr) { err = set(int(fd)) }); e != nil {
		return e
	}
	return os.NewSyscallError("setsockopt", err)
}

func (s *socket) join(l link) error {
	err := s.control(func(fd int) error {
		return syscall.SetsockoptIPMreq(fd, syscall.IPPROTO_IP, syscall.IP_ADD_MEMBERSHIP,
			&syscall.IPMreq{Multiaddr: group.Addr().As4(), Interface: l.addrs[0].Addr().As4()})
	})
	if errors.Is(err, syscall.EADDRINUSE) {
		return nil // only the addresses have changed
	}
	return err
}

func (s *socket) multicast(l link, b []byte) error {
	if err := s.control(func(fd int) error {
		return syscall.SetsockoptInet4Addr(fd, syscall.IPPROTO_IP, syscall.IP_MULTICAST_IF, l.addrs[0].Addr().As4())
	}); err != nil {
		return err
	}
	return s.send(group, b)
}

func (s *socket) send(to netip.AddrPort, b []byte) error {
	_, err := s.WriteToUDPAddrPort(b, to)
	return err
}

func (s *socket) receive(b []byte) (int, netip.AddrPort, error) { return s.ReadFromUDPAddrPort(b) }
