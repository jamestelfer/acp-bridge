//go:build windows

package crushserver

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"slices"
	"unsafe"

	"golang.org/x/sys/windows"
)

var procGetExtendedTCPTable = windows.NewLazySystemDLL("iphlpapi.dll").NewProc("GetExtendedTcpTable")

// parentPIDs returns the parent of every process.
func parentPIDs() (map[int]int, error) {
	snapshot, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return nil, err
	}
	defer func() { _ = windows.CloseHandle(snapshot) }()
	parents := map[int]int{}
	var entry windows.ProcessEntry32
	entry.Size = uint32(unsafe.Sizeof(entry))
	for err = windows.Process32First(snapshot, &entry); err == nil; err = windows.Process32Next(snapshot, &entry) {
		parents[int(entry.ProcessID)] = int(entry.ParentProcessID)
	}
	if !errors.Is(err, windows.ERROR_NO_MORE_FILES) {
		return nil, err
	}
	return parents, nil
}

// tcpTable is how GetExtendedTcpTable lays out one address family's listeners:
// a count of rows, then the rows, all in 4-byte fields.
type tcpTable struct {
	family                 uintptr
	rowSize, portAt, pidAt int
}

var tcpTables = []tcpTable{
	{family: windows.AF_INET, rowSize: 24, portAt: 8, pidAt: 20},   // MIB_TCPROW_OWNER_PID
	{family: windows.AF_INET6, rowSize: 56, portAt: 20, pidAt: 52}, // MIB_TCP6ROW_OWNER_PID
}

// anyListening reports whether one of pids is listening on port.
func anyListening(_ context.Context, pids []int, port int) (bool, error) {
	for _, t := range tcpTables {
		table, err := t.read()
		if err != nil {
			return false, fmt.Errorf("list TCP listeners: %w", err)
		}
		if len(table) < 4 {
			continue
		}
		rows := table[4:]
		for range binary.LittleEndian.Uint32(table) {
			if len(rows) < t.rowSize {
				break
			}
			// The port is in network byte order in the field's first two bytes.
			if int(binary.BigEndian.Uint16(rows[t.portAt:])) == port &&
				slices.Contains(pids, int(binary.LittleEndian.Uint32(rows[t.pidAt:]))) {
				return true, nil
			}
			rows = rows[t.rowSize:]
		}
	}
	return false, nil
}

// read returns the table's bytes.
func (t tcpTable) read() ([]byte, error) {
	const ownerPIDListener = 3 // TCP_TABLE_OWNER_PID_LISTENER
	size := uint32(16 << 10)
	for range 5 { // the table can grow between calls
		buf := make([]byte, size)
		code, _, _ := procGetExtendedTCPTable.Call(uintptr(unsafe.Pointer(&buf[0])), uintptr(unsafe.Pointer(&size)), 0, t.family, ownerPIDListener, 0) //nolint:gosec // the call writes at most size bytes to buf
		switch errno := windows.Errno(code); errno {
		case windows.ERROR_SUCCESS:
			return buf, nil
		case windows.ERROR_INSUFFICIENT_BUFFER: // size now says how much is needed
		default:
			return nil, errno
		}
	}
	return nil, windows.ERROR_INSUFFICIENT_BUFFER
}
