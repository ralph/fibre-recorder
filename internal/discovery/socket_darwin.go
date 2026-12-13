package discovery

import (
	"net/netip"
	"syscall"
)

// shared are the options that let several programs use the port.
var shared = []int{syscall.SO_REUSEADDR, syscall.SO_REUSEPORT}

// bindTo is everything: macOS can't send from a socket that has the group's
// address. Its own service gets everything all the same.
var bindTo = netip.IPv4Unspecified()
