package api

import (
	"golang.org/x/sys/unix"
	"net"
)

func firstPeer(c *net.UnixConn, uid uint32) bool {
	raw, err := c.SyscallConn()
	if err != nil {
		return false
	}
	ok := false
	err = raw.Control(func(fd uintptr) {
		cred, e := unix.GetsockoptXucred(int(fd), unix.SOL_LOCAL, unix.LOCAL_PEERCRED)
		ok = e == nil && cred.Uid == uid
	})
	return err == nil && ok
}
