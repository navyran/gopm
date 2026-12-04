//go:build !linux && !darwin

package main

import (
	"context"
	"syscall"

	systemnet "github.com/shirou/gopsutil/v4/net"
)

func hostListeningPorts(ctx context.Context) ([]hostPort, bool, error) {
	connections, err := systemnet.ConnectionsWithContext(ctx, "inet")
	if err != nil {
		return nil, false, err
	}
	partial := ctx.Err() != nil
	seen := make(map[hostPort]struct{})
	ports := make([]hostPort, 0)
	for _, c := range connections {
		if c.Laddr.Port == 0 {
			continue
		}
		var row hostPort
		switch c.Family {
		case syscall.AF_INET:
			row.Family = "ipv4"
		case syscall.AF_INET6:
			row.Family = "ipv6"
		default:
			continue
		}
		switch c.Type {
		case syscall.SOCK_STREAM:
			if c.Status != "LISTEN" {
				continue
			}
			row.Protocol = "tcp"
		case syscall.SOCK_DGRAM:
			if c.Raddr.Port != 0 {
				continue
			}
			row.Protocol = "udp"
		default:
			continue
		}
		row.Address, row.Port, row.PID = c.Laddr.IP, c.Laddr.Port, max(0, c.Pid)
		if _, ok := seen[row]; !ok {
			ports = append(ports, row)
			seen[row] = struct{}{}
		}
	}
	return ports, partial, nil
}
