//go:build windows

package vss

import (
	"errors"
	"fmt"
	"runtime"
	"syscall"
	"time"
	"unsafe"

	"github.com/go-ole/go-ole"
	"golang.org/x/sys/windows"
)

// Unirea fork, 23 December 2026: one snapshot set for all volumes of a
// backup, with the steps of newVssSnapshot, and the state the programs
// (writers) report after it.

func volumeSize(volume string) uint64 {
	p, err := windows.UTF16PtrFromString(volume)
	if err != nil {
		return 0
	}
	var total uint64
	if windows.GetDiskFreeSpaceEx(p, nil, &total, nil) != nil {
		return 0
	}
	return total
}

// snapshotVolumes creates one snapshot set of volumes and returns the device
// path of each. A volume that Windows does not accept into the set is left
// out of the result.
func snapshotVolumes(volumes []string, timeout time.Duration, onErr ErrorHandler) (devs map[string]string, closeFn func() error, err error) {
	// COM is initialized per OS thread; keep the VSS conversation on one.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	is64Bit, err := isRunningOn64BitWindows()
	if err != nil {
		return nil, nil, err
	}
	if is64Bit != (runtime.GOARCH == "amd64") {
		return nil, nil, newVssTextError("VSS needs a program compiled for this Windows")
	}
	deadline := time.Now().Add(timeout)
	unknown, err := initializeVssCOMInterface()
	if unknown != nil {
		defer unknown.Release()
	}
	if err != nil {
		return nil, nil, err
	}
	com, err := queryInterface(unknown, UUID_IVSS)
	if err != nil {
		return nil, nil, err
	}
	vss := (*IVssBackupComponents)(unsafe.Pointer(com)) // #nosec G103 -- COM call through the VSS interface's vtable
	prepared := false
	defer func() {
		if err != nil {
			if prepared {
				_ = vss.AbortBackup()
			}
			vss.Release() // also deletes the snapshots of an unfinished set
		}
	}()
	provider, err := getProviderID("")
	if err != nil {
		return nil, nil, err
	}
	if err = vss.InitializeForBackup(); err != nil {
		return nil, nil, err
	}
	if err = vss.SetContext(VSS_CTX_BACKUP); err != nil {
		return nil, nil, err
	}
	if err = vss.SetBackupState(false, false, VSS_BT_COPY, false); err != nil {
		return nil, nil, err
	}
	if err = callAsyncFunctionAndWait(vss.GatherWriterMetadata, "GatherWriterMetadata", deadline); err != nil {
		return nil, nil, err
	}
	const retry = 5 * time.Second
	for {
		_, err = vss.StartSnapshotSet()
		if errors.Is(err, VSS_E_SNAPSHOT_SET_IN_PROGRESS) && time.Now().Add(retry).Before(deadline) {
			time.Sleep(retry)
			continue
		}
		break
	}
	if err != nil {
		return nil, nil, err
	}
	ids := map[string]ole.GUID{}
	for _, v := range volumes {
		if ok, err := vss.IsVolumeSupported(provider, v); err != nil || !ok {
			continue
		}
		var id ole.GUID
		if err := vss.AddToSnapshotSet(v, provider, &id); err != nil {
			continue
		}
		ids[v] = id
	}
	if len(ids) == 0 {
		err = newVssTextError("no volume could join the snapshot set")
		return nil, nil, err
	}
	prepared = true
	if err = callAsyncFunctionAndWait(vss.PrepareForBackup, "PrepareForBackup", deadline); err != nil {
		return nil, nil, err
	}
	if err = callAsyncFunctionAndWait(vss.DoSnapshotSet, "DoSnapshotSet", deadline); err != nil {
		return nil, nil, err
	}
	devs = map[string]string{}
	for v, id := range ids {
		var props vssSnapshotProperties
		if err = vss.GetSnapshotProperties(id, &props); err != nil {
			return nil, nil, err
		}
		devs[v] = props.GetSnapshotDeviceObject()
		_ = vssFreeSnapshotProperties(&props)
	}
	for _, w := range vss.failedWriters(deadline) {
		if holdsData(w) {
			onErr(w, errors.New("this program did not prepare its data for the copy; its databases are copied as after a power cut and may need repair when recovered"))
		}
	}
	return devs, func() error {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		_ = ole.CoInitializeEx(0, ole.COINIT_MULTITHREADED) // S_FALSE if already initialized
		defer vss.Release()                                 // deletes what is left of the set
		if err := callAsyncFunctionAndWait(vss.BackupComplete, "BackupComplete", time.Now().Add(timeout)); err != nil {
			return err
		}
		var first error
		for _, id := range ids {
			if _, _, err := vss.DeleteSnapshots(id); err != nil && first == nil {
				first = fmt.Errorf("delete snapshot: %w", err)
			}
		}
		return first
	}, nil
}

// firstFailedState: every VSS_WRITER_STATE from VSS_WS_FAILED_AT_IDENTIFY on
// is a failure.
const firstFailedState = 6

// failedWriters names the programs that report a failure after the snapshot.
// Best effort: the snapshot itself exists.
func (vss *IVssBackupComponents) failedWriters(deadline time.Time) []string {
	if callAsyncFunctionAndWait(vss.gatherWriterStatusAsync, "GatherWriterStatus", deadline) != nil {
		return nil
	}
	defer func() {
		_, _, _ = syscall.SyscallN(vss.getVTable().freeWriterStatus, uintptr(unsafe.Pointer(vss))) // #nosec G103 -- COM call through the VSS interface's vtable
	}()
	var n uint32
	if r, _, _ := syscall.SyscallN(vss.getVTable().getWriterStatusCount, uintptr(unsafe.Pointer(vss)), uintptr(unsafe.Pointer(&n))); HRESULT(r) != S_OK { // #nosec G103 -- COM call through the VSS interface's vtable
		return nil
	}
	var out []string
	for i := range n {
		var instance, writer ole.GUID
		var name *uint16
		var state uint32
		var failure uint32
		r, _, _ := syscall.SyscallN(vss.getVTable().getWriterStatus, uintptr(unsafe.Pointer(vss)), uintptr(i), // #nosec G103 -- COM call through the VSS interface's vtable
			uintptr(unsafe.Pointer(&instance)), uintptr(unsafe.Pointer(&writer)), uintptr(unsafe.Pointer(&name)), // #nosec G103 -- COM call through the VSS interface's vtable
			uintptr(unsafe.Pointer(&state)), uintptr(unsafe.Pointer(&failure))) // #nosec G103 -- COM call through the VSS interface's vtable
		if HRESULT(r) != S_OK {
			continue
		}
		if name != nil {
			if state >= firstFailedState || failure != 0 {
				out = append(out, windows.UTF16PtrToString(name))
			}
			_ = ole.SysFreeString((*int16)(unsafe.Pointer(name))) // #nosec G103 -- a BSTR the call allocated
		}
	}
	return out
}

func (vss *IVssBackupComponents) gatherWriterStatusAsync() (*IVSSAsync, error) {
	var unknown *ole.IUnknown
	r, _, _ := syscall.SyscallN(vss.getVTable().gatherWriterStatus, uintptr(unsafe.Pointer(vss)), uintptr(unsafe.Pointer(&unknown))) // #nosec G103 -- COM call through the VSS interface's vtable
	return vss.convertToVSSAsync(unknown, newVssErrorIfResultNotOK("GatherWriterStatus() failed", HRESULT(r)))
}
