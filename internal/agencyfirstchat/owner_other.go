//go:build !linux

package agencyfirstchat

import (
	"net"
	"os"
)

func privateOwner(os.FileInfo) bool           { return false }
func approvedPeer(*net.UnixConn, string) bool { return false }
