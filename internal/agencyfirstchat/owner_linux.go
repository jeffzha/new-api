package agencyfirstchat

import (
	"net"
	"os"
	"strconv"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

func privateOwner(info os.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && stat.Uid == uint32(os.Geteuid())
}

// The listener must run in the host PID namespace. Bind the reviewed gateway
// process, not just the uid shared by container roots. PID reuse is not enough.
func approvedPeer(c *net.UnixConn, identity string) bool {
	raw, err := c.SyscallConn()
	if err != nil {
		return false
	}
	var peer *unix.Ucred
	if err = raw.Control(func(fd uintptr) { peer, _ = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED) }); err != nil || peer == nil || peer.Pid <= 0 || peer.Uid != uint32(os.Geteuid()) {
		return false
	}
	pid := strconv.Itoa(int(peer.Pid))
	data, err := os.ReadFile("/proc/" + pid + "/stat")
	if err != nil {
		return false
	}
	ticks := startTicks(string(data))
	return ticks != "" && identity == pid+":"+ticks
}

func startTicks(stat string) string {
	// comm can itself contain spaces and closing parentheses.
	end := strings.LastIndex(stat, ") ")
	if end < 0 {
		return ""
	}
	fields := strings.Fields(stat[end+2:])
	if len(fields) <= 19 {
		return ""
	}
	return fields[19]
}
