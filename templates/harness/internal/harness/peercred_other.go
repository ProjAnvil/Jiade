//go:build !linux

package harness

import "net"

// peerUID is available only on Linux containers. Local unit tests on macOS
// run with the workload identity mesh disabled.
func peerUID(_ net.Conn) (uint32, bool) { return 0, false }
