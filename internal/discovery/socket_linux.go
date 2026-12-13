package discovery

import "syscall"

// shared are the options that let several programs use the port.
var shared = []int{syscall.SO_REUSEADDR}

// bindTo is the group: an answer to Avahi alone must not end up here.
var bindTo = group.Addr()
