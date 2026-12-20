//go:build darwin && cgo

package main

/*
#include <launch.h>
#include <stdlib.h>
#include <unistd.h>
#include <errno.h>
static int first_listener(int *fd) {
 int *fds=NULL;
 size_t count=0;
 int err=launch_activate_socket("FirstAuthority",&fds,&count);
 if(err) return err;
 if(count==1) *fd=fds[0];
 else {for(size_t i=0;i<count;i++) close(fds[i]);err=EINVAL;}
 free(fds);
 return err;
}
*/
import "C"
import (
	"fmt"
	"net"
	"os"
	"syscall"
	"tinyserve/internal/api"
)

func activateFirst(h *api.Handler) (func(), error) {
	var fd C.int
	if rc := C.first_listener(&fd); rc != 0 {
		return nil, syscall.Errno(rc)
	}
	f := os.NewFile(uintptr(fd), "FirstAuthority")
	defer f.Close()
	ln, err := net.FileListener(f)
	if err != nil {
		return nil, err
	}
	u, ok := ln.(*net.UnixListener)
	if !ok {
		ln.Close()
		return nil, fmt.Errorf("expected unix socket")
	}
	u.SetUnlinkOnClose(false)
	stop, err := h.StartFirstAuthority(u)
	if err != nil {
		ln.Close()
	}
	return stop, err
}
