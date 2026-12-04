package main

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

type linuxSocket struct {
	port   hostPort
	owners map[int32]struct{}
}

func hostListeningPorts(ctx context.Context) ([]hostPort, bool, error) {
	sockets := make(map[uint64]*linuxSocket)
	partial := false
	for _, table := range []struct{ file, protocol, family string }{
		{"tcp", "tcp", "ipv4"}, {"tcp6", "tcp", "ipv6"}, {"udp", "udp", "ipv4"}, {"udp6", "udp", "ipv6"},
	} {
		file, err := os.Open(filepath.Join("/proc/self/net", table.file))
		if errors.Is(err, os.ErrNotExist) && table.family == "ipv6" {
			continue
		}
		if err != nil {
			return nil, false, err
		}
		parsePartial, err := readLinuxSockets(ctx, file, table.protocol, table.family, sockets)
		file.Close()
		if err != nil {
			return nil, false, err
		}
		partial = partial || parsePartial
	}
	proc, err := os.ReadDir("/proc")
	if err != nil {
		return nil, false, err
	}
	for _, entry := range proc {
		if ctx.Err() != nil {
			partial = true
			break
		}
		pid, err := strconv.ParseInt(entry.Name(), 10, 32)
		if err != nil || pid <= 0 || !entry.IsDir() {
			continue
		}
		fdDir := filepath.Join("/proc", entry.Name(), "fd")
		if err := findLinuxSocketOwners(ctx, fdDir, int32(pid), sockets); err != nil && !errors.Is(err, os.ErrNotExist) {
			partial = true
		}
	}
	ports := make([]hostPort, 0, len(sockets))
	for _, socket := range sockets {
		if len(socket.owners) == 0 {
			ports = append(ports, socket.port)
			partial = true
			continue
		}
		for pid := range socket.owners {
			row := socket.port
			row.PID = pid
			ports = append(ports, row)
		}
	}
	return ports, partial, nil
}

func readLinuxSockets(ctx context.Context, file io.Reader, protocol, family string, sockets map[uint64]*linuxSocket) (bool, error) {
	scan := bufio.NewScanner(file)
	scan.Scan() // headings
	partial := false
	for scan.Scan() {
		if ctx.Err() != nil {
			return true, nil
		}
		fields := strings.Fields(scan.Text())
		if len(fields) < 10 {
			partial = true
			continue
		}
		if protocol == "tcp" && fields[3] != "0A" || protocol == "udp" && !strings.HasSuffix(fields[2], ":0000") {
			continue
		}
		address, port, ok := linuxSocketAddress(fields[1], family)
		inode, err := strconv.ParseUint(fields[9], 10, 64)
		if !ok || err != nil || inode == 0 {
			partial = true
			continue
		}
		if port != 0 {
			sockets[inode] = &linuxSocket{port: hostPort{Protocol: protocol, Family: family, Address: address, Port: port}}
		}
	}
	return partial, scan.Err()
}

func linuxSocketAddress(raw, family string) (string, uint32, bool) {
	address, portHex, ok := strings.Cut(raw, ":")
	port, err := strconv.ParseUint(portHex, 16, 16)
	length := 8
	if family == "ipv6" {
		length = 32
	}
	if !ok || err != nil || len(address) != length {
		return "", 0, false
	}
	var bytes [16]byte
	for offset := 0; offset < length; offset += 8 {
		word, err := strconv.ParseUint(address[offset:offset+8], 16, 32)
		if err != nil {
			return "", 0, false
		}
		binary.NativeEndian.PutUint32(bytes[offset/2:], uint32(word))
	}
	ip, ok := netip.AddrFromSlice(bytes[:length/2])
	return ip.String(), uint32(port), ok
}

func findLinuxSocketOwners(ctx context.Context, fdDir string, pid int32, sockets map[uint64]*linuxSocket) error {
	dir, err := os.Open(fdDir)
	if err != nil {
		return err
	}
	defer dir.Close()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		names, err := dir.Readdirnames(128)
		for _, fd := range names {
			target, readErr := os.Readlink(filepath.Join(fdDir, fd))
			if readErr != nil && !errors.Is(readErr, os.ErrNotExist) {
				return readErr
			}
			if !strings.HasPrefix(target, "socket:[") || !strings.HasSuffix(target, "]") {
				continue
			}
			inode, _ := strconv.ParseUint(target[len("socket:["):len(target)-1], 10, 64)
			if socket := sockets[inode]; socket != nil {
				if socket.owners == nil {
					socket.owners = make(map[int32]struct{})
				}
				socket.owners[pid] = struct{}{}
			}
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
	}
}
