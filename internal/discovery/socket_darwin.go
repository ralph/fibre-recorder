package discovery

import "syscall"

// shared are the options that let several programs use the port.
var shared = [][3]int{{syscall.SOL_SOCKET, syscall.SO_REUSEADDR, 1}, {syscall.SOL_SOCKET, syscall.SO_REUSEPORT, 1}}
