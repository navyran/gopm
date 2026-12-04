package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/netip"
	"os/exec"
	"strconv"
	"strings"
)

func hostListeningPorts(ctx context.Context) ([]hostPort, bool, error) {
	// netstat can expose sockets whose descriptors are hidden from lsof.
	// lsof can see newer sockets and report every visible descriptor owner.
	seen := make(map[hostPort]struct{})
	var sourceErr error
	partial := false
	completed := 0
	add := func(rows []hostPort, incomplete bool, err error) {
		sourceErr = errors.Join(sourceErr, err)
		partial = partial || incomplete || err != nil
		if err == nil {
			completed++
		}
		for _, row := range rows {
			seen[row] = struct{}{}
		}
	}
	for _, protocol := range []string{"tcp", "udp"} {
		output, err := exec.CommandContext(ctx, "/usr/sbin/netstat", "-anWv", "-p", protocol).Output()
		if err != nil {
			add(nil, true, err)
			continue
		}
		add(readDarwinSockets(bytes.NewReader(output), protocol))
	}
	output, err := exec.CommandContext(ctx, "/usr/sbin/lsof", "-nP", "-iTCP", "-iUDP", "-F0pftPnT").Output()
	if err != nil {
		add(nil, true, err)
	} else {
		add(readDarwinSocketOwners(output), false, nil)
	}
	if completed == 0 {
		return nil, false, sourceErr
	}
	ports := make([]hostPort, 0, len(seen))
	for row := range seen {
		ports = append(ports, row)
	}
	return ports, partial, nil
}

func readDarwinSockets(reader io.Reader, protocol string) ([]hostPort, bool, error) {
	scan := bufio.NewScanner(reader)
	rows := make([]hostPort, 0)
	partial := false
	for scan.Scan() {
		fields := strings.Fields(scan.Text())
		if len(fields) == 0 || !strings.HasPrefix(fields[0], protocol) {
			continue
		}
		ownerStart := 10 // TCP includes the state field before the counters.
		if protocol == "udp" {
			ownerStart = 9
		}
		if len(fields) < ownerStart {
			partial = true
			continue
		}
		if protocol == "tcp" && fields[5] != "LISTEN" || protocol == "udp" && fields[4] != "*.*" {
			continue
		}
		local := fields[3]
		dot := strings.LastIndexByte(local, '.')
		if dot <= 0 {
			partial = true
			continue
		}
		if local[dot+1:] == "*" { // Unbound socket.
			continue
		}
		port, err := strconv.ParseUint(local[dot+1:], 10, 16)
		if err != nil || port == 0 {
			partial = true
			continue
		}
		row := hostPort{Protocol: protocol, Address: local[:dot], Port: uint32(port)}
		// The process label may contain spaces. Eight numeric socket fields follow it.
		if ownerEnd := len(fields) - 8; ownerEnd > ownerStart {
			label := strings.Join(fields[ownerStart:ownerEnd], " ")
			if colon := strings.LastIndexByte(label, ':'); colon >= 0 {
				pid, _ := strconv.ParseInt(label[colon+1:], 10, 32)
				if pid > 0 {
					row.PID = int32(pid)
				}
			}
		}
		if row.PID == 0 {
			partial = true
		}
		for _, suffix := range fields[0][len(protocol):] {
			switch suffix {
			case '4':
				row.Family = "ipv4"
			case '6':
				row.Family = "ipv6"
			default:
				partial = true
				continue
			}
			normalized := row
			normalized.Address = darwinSocketAddress(row.Address, row.Family)
			rows = append(rows, normalized)
		}
	}
	return rows, partial, scan.Err()
}

func readDarwinSocketOwners(output []byte) []hostPort {
	var rows []hostPort
	var pid int32
	var row hostPort
	var endpoint string
	var listening bool
	flush := func() {
		switch row.Protocol {
		case "tcp":
			if !listening {
				return
			}
		case "udp":
			if strings.Contains(endpoint, "->") {
				return
			}
		default:
			return
		}
		address, portText, err := net.SplitHostPort(endpoint)
		if err != nil || row.PID <= 0 || row.Family == "" {
			return
		}
		port, err := strconv.ParseUint(portText, 10, 16)
		if err != nil || port == 0 {
			return
		}
		row.Address = darwinSocketAddress(address, row.Family)
		row.Port = uint32(port)
		rows = append(rows, row)
	}
	// lsof terminates fields with NUL and process/file records with newline.
	for field := range strings.SplitSeq(string(output), "\x00") {
		field = strings.TrimPrefix(field, "\n")
		if field == "" {
			continue
		}
		value := field[1:]
		switch field[0] {
		case 'p':
			flush()
			parsed, _ := strconv.ParseInt(value, 10, 32)
			pid = int32(parsed)
			row = hostPort{}
		case 'f':
			flush()
			row = hostPort{PID: pid}
			endpoint, listening = "", false
		case 't':
			switch value {
			case "IPv4":
				row.Family = "ipv4"
			case "IPv6":
				row.Family = "ipv6"
			}
		case 'P':
			row.Protocol = strings.ToLower(value)
		case 'n':
			endpoint = value
		case 'T':
			listening = listening || value == "ST=LISTEN"
		}
	}
	flush()
	return rows
}

func darwinSocketAddress(address, family string) string {
	if address == "*" {
		if family == "ipv4" {
			return "0.0.0.0"
		}
		return "::"
	}
	if ip, err := netip.ParseAddr(address); err == nil {
		return ip.String()
	}
	return address
}
