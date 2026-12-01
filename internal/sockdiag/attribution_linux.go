//go:build linux

package sockdiag

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
)

func attributedListeners(ctx context.Context, port int, processes func() ([]int, error)) ([]AttributedListener, error) {
	listeners, err := AllTCPListeners(ctx)
	if err != nil {
		return nil, fmt.Errorf("sockdiag: inspect TCP listeners: %w", err)
	}
	session, err := processes()
	if err != nil {
		return nil, fmt.Errorf("sockdiag: list managed worker processes: %w", err)
	}
	held, err := heldLinuxSockets(session)
	if err != nil {
		return nil, err
	}
	uid := uint32(os.Geteuid()) //nolint:gosec // effective UID is non-negative
	return attributeLinuxListeners(listeners, port, uid, held), nil
}

func attributeLinuxListeners(listeners []Listener, port int, uid uint32, held map[uint32]bool) []AttributedListener {
	var sockets []AttributedListener
	for _, listener := range listeners {
		own := listener.UID == uid && held[listener.Inode]
		if own || int(listener.Address.Port()) == port {
			sockets = append(sockets, AttributedListener{
				Address:  listener.Address,
				Own:      own,
				Identity: uint64(listener.Inode),
			})
		}
	}
	return sockets
}

func heldLinuxSockets(processes []int) (map[uint32]bool, error) {
	return heldLinuxSocketsFrom(processes, readLinuxDirNames, os.Readlink)
}

func heldLinuxSocketsFrom(processes []int, names func(string) ([]string, error), readlink func(string) (string, error)) (map[uint32]bool, error) {
	held := map[uint32]bool{}
	for _, pid := range processes {
		if err := holdLinuxProcessSockets(pid, held, names, readlink); err != nil {
			return nil, err
		}
	}
	return held, nil
}

func holdLinuxProcessSockets(pid int, held map[uint32]bool, names func(string) ([]string, error), readlink func(string) (string, error)) error {
	dir := fmt.Sprintf("/proc/%d/fd", pid)
	entries, err := names(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return linuxDescriptorError(fmt.Errorf("sockdiag: read open files of process %d: %w", pid, err))
	}
	for _, name := range entries {
		inode, ok, err := linuxSocketInode(dir+"/"+name, readlink)
		if err != nil {
			return err
		}
		if ok {
			held[inode] = true
		}
	}
	return nil
}

func linuxDescriptorError(err error) error {
	if errors.Is(err, os.ErrPermission) {
		return fmt.Errorf("%w: %w", ErrIncompleteObservation, err)
	}
	return err
}

func linuxSocketInode(link string, readlink func(string) (string, error)) (uint32, bool, error) {
	target, err := readlink(link)
	if errors.Is(err, os.ErrNotExist) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, linuxDescriptorError(fmt.Errorf("sockdiag: read descriptor %s: %w", link, err))
	}
	inode, ok := strings.CutPrefix(target, "socket:[")
	if !ok {
		return 0, false, nil
	}
	value, err := strconv.ParseUint(strings.TrimSuffix(inode, "]"), 10, 32)
	return uint32(value), err == nil, nil
}

func readLinuxDirNames(dir string) ([]string, error) {
	file, err := os.Open(dir) //nolint:gosec // /proc descriptor directory of a managed process
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", dir, err)
	}
	defer func() { _ = file.Close() }()
	names, err := file.Readdirnames(-1)
	if err != nil {
		return nil, fmt.Errorf("list %s: %w", dir, err)
	}
	return names, nil
}
