package wbexec

import (
	"net"
	"os/exec"
	"strconv"
)

func netJoinHostPort(host string, port int) string {
	return net.JoinHostPort(host, strconv.Itoa(port))
}

func lookPath(name string) (string, error) {
	return exec.LookPath(name)
}
