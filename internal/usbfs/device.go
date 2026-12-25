package usbfs

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

// ErrDriverNotRebound reports that a kernel driver this process detached is
// still not bound to the interface after USBDEVFS_CONNECT returned success.
//
// The two are not the same thing, and that is the whole point of this sentinel.
// USBDEVFS_CONNECT means "the re-probe request was accepted" -- the kernel calls
// device_attach() on the interface and reports whether the *call* worked, not
// whether any driver claimed it. A driver that declines, or that cannot bind an
// interface in isolation, leaves the interface unbound behind a successful
// ioctl.
//
// That is exactly what a VFLEX does. Driving a second unit (serial 58b4f621) on
// 2026-08-21, `gflex --transport usb info` left /dev/snd/midiC2D* gone and it
// never came back: sysfs showed interface 1.1 (MIDIStreaming) with no driver
// bound while 1.0 stayed bound to snd-usb-audio, and a standalone probe issued
// USBDEVFS_CONNECT on 1.1 and got success while the interface stayed unbound.
// snd-usb-audio appears to bind the MIDI interface only while probing the whole
// audio function, so re-probing 1.1 alone does not recreate the card's rawmidi
// node. Only a physical replug restored it.
//
// Nothing in this package can undo that, so an error carrying this sentinel is a
// report rather than a failure to retry: the remedy to offer the user is to
// replug the device.
var ErrDriverNotRebound = errors.New("usbfs: the detached kernel driver did not rebind; replug the device")

// Transfer sizing and timing limits.
const (
	// MaxBulkTransferSize is the kernel's MAX_USBFS_BUFFER_SIZE. A larger
	// USBDEVFS_BULK is rejected with EINVAL, so it is caught here instead
	// where the message can say why.
	MaxBulkTransferSize = 16384
	// MaxControlTransferSize is the kernel's control-transfer limit: usbfs
	// bounces wLength above one page. One page is at least 4 KiB on every
	// architecture, so this is the portable floor.
	MaxControlTransferSize = 4096
	// DefaultTimeout is substituted when a caller passes a zero timeout and
	// the context carries no deadline. usbfs reads a zero timeout as "wait
	// forever", which would wedge the CLI on an unresponsive device; nothing
	// in this package ever passes the kernel a literal zero.
	DefaultTimeout = 5 * time.Second

	// maxTimeoutMs caps the millisecond field so a very distant context
	// deadline cannot overflow it.
	maxTimeoutMs = 1<<31 - 1

	// maxDescriptorBytes bounds the descriptor read. Real blobs are a few
	// hundred bytes; this only stops a runaway loop.
	maxDescriptorBytes = 64 * 1024

	// driverRebindSettle bounds how long attachDriver keeps looking for a driver
	// on an interface it has just asked the kernel to re-probe, and
	// driverRebindPoll is how often it looks. USB drivers are probed
	// synchronously from device_attach(), so on the kernel ErrDriverNotRebound
	// was observed on the answer is already final when the ioctl returns; the
	// wait is insurance against a kernel that probes asynchronously, where
	// reading the gap between the ioctl and the bind as a failure would tell a
	// user to replug a device that was about to come back on its own. It is only
	// ever paid on the path that is about to report a problem.
	driverRebindSettle = 50 * time.Millisecond
	driverRebindPoll   = 10 * time.Millisecond
)

// Device is an open usbfs handle.
//
// A Device is safe for concurrent use. Transfers do not serialise against each
// other -- the kernel handles concurrent URBs on distinct endpoints -- but the
// bookkeeping of claimed interfaces does, and a transfer submitted while
// ReleaseInterface is in flight is refused rather than run (see releasing).
type Device struct {
	f   *os.File
	ref DeviceRef

	// ioctlFn, when non-nil, stands in for the syscall. Nothing in production
	// ever sets it: it exists so the claim/release bookkeeping -- which decides
	// whether a detached kernel driver ever gets rebound, and whose failure
	// modes all live on error paths a real device will not produce on demand --
	// can be driven against scripted errnos. It is set at construction and
	// never written afterwards, so it needs no lock.
	ioctlFn func(req uintptr, arg unsafe.Pointer, retryEINTR bool) (int, error)

	// releasing is set for the span of ReleaseInterface: from before
	// USBDEVFS_RELEASEINTERFACE until after the USBDEVFS_CONNECT that hands the
	// interface back to its kernel driver. Transfers submitted inside that window
	// are refused.
	//
	// They have to be, because usbfs will claim an interface *for* a process that
	// did not. proc_bulk runs checkintf(), which on an interface this fd does not
	// hold logs "did not claim interface N before use" and claims it anyway -- so
	// a transfer landing between the two ioctls re-binds usbfs to the interface,
	// and the USBDEVFS_CONNECT that follows takes proc_ioctl's `else retval =
	// -EBUSY` arm without ever calling device_attach(). snd-usb-audio is never
	// offered the interface back and the ALSA MIDI port stays missing until the
	// device is replugged (SPEC.md §4.2), which is the exact outcome
	// ReleaseInterface exists to prevent. The layer above cannot close that
	// window on its own: the USB-MIDI reader checks its closed flag and its
	// context before calling Transfer and can be descheduled between the check
	// and the ioctl.
	//
	// A flag rather than a lock, deliberately. Excluding transfers with a mutex
	// would make the release wait out whatever IN transfer is in flight, and on
	// the MIDI reader that is a 100 ms poll paid on every close of a command
	// whose device work is around 45 ms (SPEC.md §14.15). Nor is it needed: a
	// transfer already inside the ioctl passed checkintf() while the claim was
	// still held and is harmless. Only a new submission has to be kept out.
	//
	// It is per-Device rather than per-interface because the window is the
	// teardown of a device that this package's callers drive one interface at a
	// time -- usbmidi and the flasher each claim exactly one -- and because the
	// racing reader knows nothing about which interface is being released anyway.
	// It is a counter rather than a boolean so overlapping ReleaseInterface or
	// Close calls cannot clear the guard while another release is still between
	// USBDEVFS_RELEASEINTERFACE and USBDEVFS_CONNECT.
	releasing atomic.Int32

	mu sync.Mutex
	// claimed maps an interface number to what claiming it took away, which is
	// what tells ReleaseInterface what it owes the system back.
	claimed map[int]claimState
	cfg     *Config
}

// claimState is what one claimed interface owes when it is released.
type claimState struct {
	// detached records that the claim asked the kernel to unbind whatever driver
	// held the interface, which is what makes the release owe a USBDEVFS_CONNECT.
	detached bool
	// hadDriver records that sysfs showed a driver actually bound to the
	// interface immediately before the claim.
	//
	// It is deliberately not the same fact as detached. A claim with detach
	// requested succeeds whether or not anything was bound -- the bootloader's
	// vendor-class interface has no driver at all and is claimed the same way --
	// and once the claim has happened there is no way to tell the two apart. Yet
	// that difference is precisely what decides whether an interface left
	// unbound after the reattach is a regression worth reporting
	// (ErrDriverNotRebound, snd-usb-audio in application mode) or the expected
	// resting state that reporting would turn into a false alarm on the firmware
	// path. So it is read before anything is detached, and carried here.
	hadDriver bool
}

// Open opens the usbfs node named by ref.
//
// The node is root-only on a stock system; a failure here is usually
// ErrPermission and means the udev rule is missing (SPEC.md §4.4).
func Open(ref DeviceRef) (*Device, error) {
	if ref.Path == "" {
		return nil, errors.New("usbfs: DeviceRef has no device node path")
	}
	f, err := os.OpenFile(ref.Path, os.O_RDWR, 0)
	if err != nil {
		return nil, wrapErrno("open", ref.Path, err)
	}
	return &Device{f: f, ref: ref, claimed: make(map[int]claimState)}, nil
}

// String renders the device for diagnostics.
func (d *Device) String() string { return d.ref.String() }

// Close releases any interfaces still claimed -- reattaching kernel drivers as
// it goes -- and then closes the file descriptor.
//
// The order matters. Closing the fd alone would make the kernel drop the usbfs
// claim, but it would not rebind the driver that was detached, so the ALSA card
// would stay missing. See ReleaseInterface.
func (d *Device) Close() error {
	type claimedIface struct {
		num int
		st  claimState
	}
	// Drain d.claimed atomically so Close racing with ReleaseInterface (or a
	// second Close) cannot release or reattach the same interface twice.
	d.mu.Lock()
	entries := make([]claimedIface, 0, len(d.claimed))
	for n, st := range d.claimed {
		entries = append(entries, claimedIface{num: n, st: st})
	}
	clear(d.claimed)
	d.mu.Unlock()
	sort.Slice(entries, func(i, j int) bool { return entries[i].num < entries[j].num })

	var firstErr error
	for _, e := range entries {
		if err := d.release(e.num, e.st); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if err := d.f.Close(); err != nil && firstErr == nil {
		firstErr = wrapErrno("close", d.ref.Path, err)
	}
	return firstErr
}

// Descriptors reads and parses the device's descriptor blob.
//
// Reading a usbfs file from offset 0 yields the 18-byte device descriptor
// immediately followed by every configuration descriptor tree, which is a
// cheaper and more complete source than either sysfs or a GET_DESCRIPTOR
// control transfer. The result is cached and must be treated as read-only;
// SetConfiguration drops the cache, since it changes the answer.
//
// Because the blob flattens every configuration together, the returned
// Config.Interfaces is narrowed to the configuration the device currently has
// selected whenever the device declares more than one and that selection can be
// determined from sysfs. Without the narrowing, a selection by interface number
// could match an interface that only exists in some other configuration and then
// claim a different interface with the same number, or none at all. Config.
// Configurations always holds the full picture. The active value is read from
// sysfs alone, never from the device, so this stays free of bus traffic and of a
// context; a device whose configuration cannot be read that way is simply left
// unnarrowed, which is what every caller did before this existed.
//
// This is also where the fd is checked against the device that enumeration
// described: a mismatched idVendor is an error, not a Config, because every
// later decision -- which interface to claim, which endpoints to drive, whether
// to stream firmware at it -- is made from the descriptors this returns.
func (d *Device) Descriptors() (*Config, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.cfg != nil {
		return d.cfg, nil
	}
	raw, err := d.readRawDescriptors()
	if err != nil {
		return nil, err
	}
	cfg, err := ParseDescriptors(raw)
	if err != nil {
		return nil, fmt.Errorf("usbfs: %s: %w", d.ref.Path, err)
	}
	// The blob came off the usbfs node, where the kernel has already byte-swapped
	// the device descriptor's 16-bit fields into host order -- which the parse,
	// written for wire order, would otherwise decode backwards on a big-endian
	// build and hand straight to the identity check below.
	cfg.adjustDeviceIDsHostOrder(raw)
	// The fd is the first authoritative statement of what is actually on the
	// other end. Enumeration read idVendor from sysfs and then *synthesised*
	// the node path from busnum/devnum (Enumerate), and /dev/bus/usb/BBB/DDD is
	// a bus-address slot the kernel reuses -- so a device unplugged between
	// enumeration and Open can be replaced by an unrelated one that happens to
	// land in the freed slot, and nothing before this point would notice.
	// Both sides are guarded on being non-zero: a hand-built DeviceRef carries
	// no vendor ID (see Configuration), and a blob whose device descriptor was
	// shorter than 12 bytes yields none either.
	if d.ref.VendorID != 0 && cfg.VendorID != 0 && cfg.VendorID != d.ref.VendorID {
		return nil, fmt.Errorf("usbfs: %s now reports vendor %04x, but enumeration saw %04x: "+
			"the device at this bus address was replaced", d.ref.Path, cfg.VendorID, d.ref.VendorID)
	}
	// Narrowed before the value is published, so nothing ever observes the
	// union on a device where the union would be wrong.
	if v, ok := d.sysfsConfiguration(); ok {
		cfg.Active = v
		cfg.restrictToActive()
	}
	d.cfg = cfg
	return cfg, nil
}

func (d *Device) readRawDescriptors() ([]byte, error) {
	return readDescriptorChunks(d.f, d.ref.Path)
}

// readDescriptorChunks pages a descriptor blob out of an open usbfs node.
//
// It takes the reader rather than reaching for d.f so that the kernel's one
// surprising behaviour here can be driven from a test. usbdev_read positions
// each configuration descriptor by the *raw* wTotalLength but copies only as
// many bytes as it actually parsed -- "the descriptor may claim to be longer
// than it really is ... simply don't write (skip over) unallocated parts" -- and
// still counts the full length in what it returns. So on a device whose
// configuration descriptor over-claims wTotalLength, pread reports bytes it
// never wrote, and what those bytes hold is decided entirely by the buffer
// handed in. Clearing it makes that a run of zeros, which ParseDescriptors
// rejects outright and identically every time; leaving it dirty would let the
// previous chunk's bytes be decoded as interfaces and endpoints the device never
// declared. The cost is one 4 KiB memclr per chunk on a path that runs once per
// device.
func readDescriptorChunks(r io.ReaderAt, path string) ([]byte, error) {
	const chunk = 4096
	buf := make([]byte, 0, chunk)
	tmp := make([]byte, chunk)
	var off int64
	for len(buf) < maxDescriptorBytes {
		clear(tmp)
		// ReadAt (pread) rather than Seek+Read: it needs no lock against
		// concurrent transfers and cannot be disturbed by them. usbfs
		// implements llseek, so the fd supports pread.
		n, err := r.ReadAt(tmp, off)
		if n > 0 {
			buf = append(buf, tmp[:n]...)
			off += int64(n)
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return nil, wrapErrno("read descriptors", path, err)
		}
		if n == 0 {
			break
		}
	}
	if len(buf) == 0 {
		return nil, fmt.Errorf("usbfs: %s returned no descriptor bytes", path)
	}
	return buf, nil
}

// ClaimInterface claims an interface for this process.
//
// With detachKernelDriver set, any kernel driver bound to the interface is
// detached first. The preferred mechanism is USBDEVFS_DISCONNECT_CLAIM, which
// detaches and claims in a single ioctl: doing it in two steps leaves a window
// in which udev can rebind the driver before the claim lands, and the claim
// then fails with EBUSY (SPEC.md §4.2). The two-step path is kept only as a
// fallback for kernels older than 3.4.
//
// Detaching has a visible cost on a VFLEX in application mode: while
// snd-usb-audio is detached the ALSA card and its /dev/snd/midiC*D* node
// disappear, so any DAW or PipeWire client loses the port. Always Close (or
// ReleaseInterface) so the driver is put back -- and note that on the kernel
// ErrDriverNotRebound records, putting it back does not always work: the port
// then stays missing until the device is replugged, and the release says so.
func (d *Device) ClaimInterface(num int, detachKernelDriver bool) error {
	if detachKernelDriver {
		// Read before anything is detached: afterwards "we unbound it" and
		// "nothing was ever bound" look identical, and only the first makes an
		// interface still unbound after the reattach a problem. See claimState.
		hadDriver, _ := d.interfaceDriverBound(num)
		// EXCEPT_DRIVER with "usbfs" means "detach whatever driver is bound
		// unless it is usbfs itself". That is the right filter when the bound
		// driver's name is not known ahead of time -- which is the case here,
		// since the VFLEX presents as snd-usb-audio in application mode and as
		// nothing at all in bootloader mode.
		err := d.claimDetaching(num, disconnectClaimExceptDriver, "usbfs")
		if err == nil {
			d.markClaimed(num, claimState{detached: true, hadDriver: hadDriver})
			return nil
		}
		// Only an unimplemented ioctl justifies the racy fallback. usbfs
		// answers ENOTTY for a request number it does not know, so anything
		// else -- EBUSY, EINVAL for a bad interface number, EACCES -- is a
		// real failure and is reported as it happened rather than being
		// masked by a second attempt.
		if !errors.Is(err, ErrNotSupported) {
			return err
		}
		return d.detachThenClaim(num, hadDriver)
	}
	if err := d.claim(num); err != nil {
		return err
	}
	d.markClaimed(num, claimState{})
	return nil
}

// detachThenClaim is the pre-3.4 fallback: USBDEVFS_DISCONNECT followed by
// USBDEVFS_CLAIMINTERFACE, with the window between them that
// USBDEVFS_DISCONNECT_CLAIM exists to close.
//
// Between the two ioctls the kernel driver is already unbound, so from the
// moment the detach succeeds this process owes the system a reattach -- whether
// or not the claim that follows works. The claim can genuinely fail there
// (ENOMEM, EINVAL for an interface number claimintf rejects, or udev rebinding
// and a second process winning), and simply returning would leave snd-usb-audio
// unbound with nothing anywhere recording it: d.claimed would be empty, so
// neither ReleaseInterface nor Close would ever issue USBDEVFS_CONNECT and the
// user's ALSA MIDI port would stay missing until the device was replugged.
// The reattach therefore happens here, immediately, rather than being left to a
// cleanup path that has no way to know it is owed.
func (d *Device) detachThenClaim(num int, hadDriver bool) error {
	if err := d.detachDriver(num); err != nil {
		return err
	}
	if err := d.claim(num); err != nil {
		// Nothing is claimed, so nothing goes in d.claimed; the obligation is
		// discharged here instead. A failure to rebind is reported alongside
		// the claim failure rather than replacing it -- the claim failure is
		// what the caller asked about, the rebind failure is what the user has
		// to act on.
		if aerr := d.attachDriver(num, hadDriver); aerr != nil && !errors.Is(aerr, ErrNoDevice) {
			return errors.Join(err, fmt.Errorf(
				"usbfs: interface %d could not be claimed and the kernel driver detached to claim it "+
					"is not bound again (the ALSA MIDI port will stay missing until the device "+
					"is replugged): %w", num, aerr))
		}
		return err
	}
	d.markClaimed(num, claimState{detached: true, hadDriver: hadDriver})
	return nil
}

// ReleaseInterface releases an interface and, if this process detached a kernel
// driver to claim it, asks the kernel to rebind that driver.
//
// The reattach is not optional politeness. On a VFLEX in application mode the
// detached driver is snd-usb-audio, and leaving it detached makes the user's
// ALSA MIDI port vanish until the device is physically replugged -- so the
// default rawmidi transport stops working and the failure looks like broken
// hardware. Closing the fd does not rebind it; only USBDEVFS_CONNECT does.
//
// It is also not enough. USBDEVFS_CONNECT can return success and leave the
// interface with no driver on it, which is what a VFLEX was observed doing
// (ErrDriverNotRebound), so the result is checked against sysfs rather than
// assumed and the returned error tells the user to replug. That check runs only
// where a driver was seen bound before the claim, so the bootloader's
// vendor-class interface -- which has no driver to lose -- cannot trip it.
//
// The reattach is therefore attempted whatever USBDEVFS_RELEASEINTERFACE
// answered. Ownership of the bookkeeping entry is taken atomically under d.mu
// before the ioctls run so overlapping ReleaseInterface/Close calls cannot
// double-reattach or drop the rebind obligation.
func (d *Device) ReleaseInterface(num int) error {
	d.mu.Lock()
	st := d.claimed[num]
	delete(d.claimed, num)
	d.mu.Unlock()

	return d.release(num, st)
}

func (d *Device) release(num int, st claimState) error {
	// Nothing new may enter the kernel between the release and the reattach: a
	// transfer submitted there makes usbfs claim the interface back implicitly
	// and costs the user their ALSA MIDI port. See releasing.
	d.releasing.Add(1)
	defer d.releasing.Add(-1)

	relErr := d.releaseClaim(num)

	// A device that has gone away has already released everything, and there is
	// no driver left to rebind, so that is a success with nothing left to do.
	gone := errors.Is(relErr, ErrNoDevice)
	if gone {
		relErr = nil
	}

	var attachErr error
	if st.detached && !gone {
		// ENODATA (no driver wanted the interface) is already swallowed by
		// attachDriver; ErrNoDevice here means the device vanished between the
		// two ioctls, which again leaves nothing to rebind.
		//
		// "is not bound again" rather than "could not be reattached" because
		// this now covers two different things: an ioctl that failed, and an
		// ioctl that succeeded while leaving the interface driverless
		// (ErrDriverNotRebound). The user's next move is the same either way,
		// and the wrapped error says which happened.
		if err := d.attachDriver(num, st.hadDriver); err != nil && !errors.Is(err, ErrNoDevice) {
			attachErr = fmt.Errorf("usbfs: the kernel driver detached to claim interface %d is not bound "+
				"again (the ALSA MIDI port will stay missing until the device is replugged): %w", num, err)
		}
	}

	return errors.Join(relErr, attachErr)
}

// SetInterface selects an alternate setting. The interface must already be
// claimed; the kernel refuses otherwise.
func (d *Device) SetInterface(num, alt int) error {
	si := setInterface{iface: uint32(num), altSetting: uint32(alt)}
	_, err := d.ioctl(ioctlSetInterface, unsafe.Pointer(&si), true)
	runtime.KeepAlive(&si)
	if err != nil {
		return wrapErrno(fmt.Sprintf("set interface %d alt %d", num, alt), d.ref.Path, err)
	}
	return nil
}

// Control runs a synchronous control transfer on endpoint 0.
//
// requestType is bmRequestType; its top bit selects the direction, so data is
// filled in by the device when requestType&0x80 is set and sent to the device
// otherwise. The return value is the number of bytes actually transferred,
// which for an IN transfer may be shorter than len(data).
//
// See Transfer for how ctx and timeout interact.
func (d *Device) Control(ctx context.Context, requestType, request uint8, value, index uint16, data []byte, timeout time.Duration) (int, error) {
	if len(data) > MaxControlTransferSize {
		return 0, fmt.Errorf("%w: %d bytes, the control limit is %d", ErrTooLarge, len(data), MaxControlTransferSize)
	}
	ms, err := timeoutMs(ctx, timeout)
	if err != nil {
		return 0, err
	}
	ptr, keep := bufferPointer(data)
	ct := ctrlTransfer{
		bRequestType: requestType,
		bRequest:     request,
		wValue:       value,
		wIndex:       index,
		wLength:      uint16(len(data)),
		timeout:      ms,
		data:         ptr,
	}
	// Checked immediately before the syscall so nothing sits between the check
	// and the ioctl; the diagnostic operation string is formatted only on error.
	// An interface-recipient control request goes through the same checkintf()
	// as a bulk transfer and can re-claim the interface just as readily; see
	// releasing.
	if err := d.refuseWhileReleasing(); err != nil {
		return 0, err
	}
	n, err := d.ioctl(ioctlControl, unsafe.Pointer(&ct), false)
	runtime.KeepAlive(keep)
	runtime.KeepAlive(&ct)
	if err != nil {
		return 0, wrapErrno(fmt.Sprintf("control transfer bmRequestType=0x%02x bRequest=0x%02x", requestType, request), d.ref.Path, err)
	}
	return n, nil
}

// Transfer runs a synchronous transfer on a bulk or interrupt endpoint.
//
// One entry point covers both because USBDEVFS_BULK does: the kernel looks up
// the endpoint descriptor and, for an interrupt endpoint, rewrites the pipe and
// submits an interrupt URB instead (usb_bulk_msg in drivers/usb/core/message.c).
// The name is a misnomer, not a constraint. Callers still need Endpoint.IsBulk
// and IsInterrupt for their own descriptor validation (SPEC.md §4.2).
//
// endpoint is the full bEndpointAddress, i.e. with 0x80 set for an IN endpoint;
// that is what the ioctl expects, and it is also what determines the direction
// of the transfer. Do not pass the bare 4-bit endpoint number (SPEC.md §10.2).
//
// Timeouts: usbfs takes a millisecond timeout in which 0 means "wait forever".
// timeout and ctx's deadline are both honoured -- the shorter of the two wins,
// and a zero timeout with no deadline falls back to DefaultTimeout so the
// kernel never receives a zero. Cancelling ctx does *not* abort a transfer
// already in flight: that would need the asynchronous URB interface, which this
// package deliberately does not implement. ctx is checked before submitting and
// bounds how long the ioctl can block, which is enough for a CLI.
func (d *Device) Transfer(ctx context.Context, endpoint uint8, data []byte, timeout time.Duration) (int, error) {
	if len(data) > MaxBulkTransferSize {
		return 0, fmt.Errorf("%w: %d bytes, the usbfs limit is %d", ErrTooLarge, len(data), MaxBulkTransferSize)
	}
	ms, err := timeoutMs(ctx, timeout)
	if err != nil {
		return 0, err
	}
	ptr, keep := bufferPointer(data)
	bt := bulkTransfer{
		ep:      uint32(endpoint),
		length:  uint32(len(data)),
		timeout: ms,
		data:    ptr,
	}
	// Checked immediately before the syscall so nothing but the call itself sits
	// between the check and the ioctl: the reader goroutine racing a Close is
	// exactly the caller this is here for, and every instruction in between
	// widens the window the check leaves open. The diagnostic operation string
	// is formatted only on error. See releasing.
	if err := d.refuseWhileReleasing(); err != nil {
		return 0, err
	}
	n, err := d.ioctl(ioctlBulk, unsafe.Pointer(&bt), false)
	runtime.KeepAlive(keep)
	runtime.KeepAlive(&bt)
	if err != nil {
		return 0, wrapErrno(transferOp(len(data), endpoint), d.ref.Path, err)
	}
	// A conforming kernel cannot answer this. proc_bulk copies at most
	// bt.length bytes and returns what usb_bulk_msg actually transferred, so
	// the count is always within [0, len(data)]; a device that sends more than
	// the buffer holds is a babble/overflow condition the host controller
	// reports as EOVERFLOW, which leaves on the error path above. Nor can a
	// device reach this by misbehaving -- it never gets to choose the number
	// the ioctl returns.
	//
	// The check is here because a count that did come back out of range would
	// not stay in this package: every caller slices by it (usbmidi's reader
	// takes scratch[:n] and its writer b[n:], the flasher takes buf[:n]), and
	// their own guards stop at the low end -- n <= 0 in usbmidi, n == 0 in the
	// flasher, so none of them bounds n from above. A kernel bug, a host-controller
	// fault or a struct layout that does not match this architecture's would
	// therefore surface as a panic three packages away instead of an error at
	// the syscall that produced it. One branch at this boundary covers all
	// three call sites, which is why it is not repeated at any of them.
	if n < 0 || n > len(data) {
		return 0, fmt.Errorf("usbfs: %s on %s: the kernel reported %d bytes transferred, "+
			"which is out of range for the buffer", transferOp(len(data), endpoint), d.ref.Path, n)
	}
	return n, nil
}

func transferOp(n int, endpoint uint8) string {
	dir := "OUT"
	if endpoint&endpointDirMask != 0 {
		dir = "IN"
	}
	return fmt.Sprintf("transfer %d bytes %s on endpoint 0x%02x", n, dir, endpoint)
}

// ---------------------------------------------------------------------------
// internals
// ---------------------------------------------------------------------------

func (d *Device) markClaimed(num int, st claimState) {
	d.mu.Lock()
	d.claimed[num] = st
	d.mu.Unlock()
}

func (d *Device) claim(num int) error {
	n := uint32(num)
	_, err := d.ioctl(ioctlClaimInterface, unsafe.Pointer(&n), true)
	runtime.KeepAlive(&n)
	if err != nil {
		return wrapErrno(fmt.Sprintf("claim interface %d", num), d.ref.Path, err)
	}
	return nil
}

// releaseClaim issues USBDEVFS_RELEASEINTERFACE and nothing else. Giving up the
// claim is only part of what ReleaseInterface owes; this is the ioctl on its own,
// which attachDriver also needs.
func (d *Device) releaseClaim(num int) error {
	n := uint32(num)
	_, err := d.ioctl(ioctlReleaseInterface, unsafe.Pointer(&n), true)
	runtime.KeepAlive(&n)
	if err != nil {
		return wrapErrno(fmt.Sprintf("release interface %d", num), d.ref.Path, err)
	}
	return nil
}

// refuseWhileReleasing reports the error a transfer gets when it is submitted
// into the window ReleaseInterface holds open. It is a refusal to start, not a
// failure of anything: the caller is closing the device, and the alternative is
// re-claiming an interface that is on its way back to its kernel driver.
func (d *Device) refuseWhileReleasing() error {
	if d.releasing.Load() > 0 {
		return fmt.Errorf("usbfs: transfer not submitted on %s: an interface is being released", d.ref.Path)
	}
	return nil
}

// claimDetaching issues USBDEVFS_DISCONNECT_CLAIM: detach (subject to flags)
// and claim, atomically.
func (d *Device) claimDetaching(num int, flags uint32, driver string) error {
	if len(driver) > maxDriverName {
		return fmt.Errorf("usbfs: driver name %q is longer than %d bytes", driver, maxDriverName)
	}
	dc := disconnectClaim{iface: uint32(num), flags: flags}
	// The kernel compares the whole fixed-size array, so the tail must stay
	// zeroed; copy never writes past the name.
	copy(dc.driver[:], driver)
	_, err := d.ioctl(ioctlDisconnectClaim, unsafe.Pointer(&dc), true)
	runtime.KeepAlive(&dc)
	if err != nil {
		return wrapErrno(fmt.Sprintf("detach and claim interface %d", num), d.ref.Path, err)
	}
	return nil
}

// detachDriver unbinds whatever kernel driver holds the interface, without
// claiming it. Only used on kernels too old for USBDEVFS_DISCONNECT_CLAIM.
func (d *Device) detachDriver(num int) error {
	err := d.interfaceIoctl(num, ioctlDisconnect)
	// ENODATA means no driver was bound, which is the desired end state.
	if err == nil || errors.Is(err, unix.ENODATA) {
		return nil
	}
	return wrapErrno(fmt.Sprintf("detach kernel driver from interface %d", num), d.ref.Path, err)
}

// attachDriver asks the kernel to rebind the in-tree driver for the interface
// and, when verify is set, checks that one actually did.
//
// The ioctl's own answer is not the answer the user cares about: USBDEVFS_CONNECT
// reports that the re-probe was accepted, not that a driver bound, and on a
// VFLEX those come apart (ErrDriverNotRebound). sysfs is the only place that
// says which happened, so it is read afterwards and an interface still sitting
// there driverless is reported rather than passed off as success.
//
// verify must be true only where a driver was seen bound before this process
// detached it. An interface that never had one -- the bootloader's vendor-class
// interface -- is expected to stay unbound, and reporting that would be a false
// alarm on the firmware path.
func (d *Device) attachDriver(num int, verify bool) error {
	err := d.connectDriver(num)
	// EBUSY is not a re-probe that failed; it is a re-probe that never happened.
	// proc_ioctl only calls device_attach() when intf->dev.driver is NULL and
	// answers EBUSY otherwise, so something is bound to the interface already.
	// Usually that something is usbfs itself: the kernel claims an interface
	// implicitly for a transfer submitted on one this fd does not hold (proc_bulk
	// -> checkintf -> claimintf, logged as "did not claim interface N before
	// use"), which a reader goroutine racing a Close can still just manage
	// despite the releasing flag. Handing that claim back and asking once more is
	// what stands between the user and an ALSA MIDI port that stays missing until
	// they replug, and it cannot disturb a real driver on the way: releaseintf
	// clears this fd's own claim bit and nothing else. If EBUSY comes back a
	// second time the interface is held by something this process cannot give
	// back -- another usbfs client, or a driver that has already rebound -- and
	// that is reported as it happened.
	if errors.Is(err, ErrBusy) {
		_ = d.releaseClaim(num)
		err = d.connectDriver(num)
	}
	if err != nil || !verify {
		return err
	}
	if bound, known := d.driverRebound(num); known && !bound {
		return fmt.Errorf("%w: the kernel accepted the re-probe of interface %d on %s, but sysfs shows "+
			"no driver bound to it", ErrDriverNotRebound, num, d.ref.Path)
	}
	return nil
}

// connectDriver issues USBDEVFS_CONNECT for one interface, reading ENODATA -- no
// driver wanted it -- as the success it is rather than as a failure to rebind.
func (d *Device) connectDriver(num int) error {
	err := d.interfaceIoctl(num, ioctlConnect)
	if err == nil || errors.Is(err, unix.ENODATA) {
		return nil
	}
	return wrapErrno(fmt.Sprintf("reattach kernel driver to interface %d", num), d.ref.Path, err)
}

// driverRebound is interfaceDriverBound with a short settle window, for use
// right after a re-probe was requested. See driverRebindSettle for why the wait
// exists; an interface that is already bound, or a binding state that cannot be
// determined at all, returns at once and waits for nothing.
func (d *Device) driverRebound(num int) (bound, known bool) {
	deadline := time.Now().Add(driverRebindSettle)
	for {
		bound, known = d.interfaceDriverBound(num)
		if bound || !known || !time.Now().Before(deadline) {
			return bound, known
		}
		time.Sleep(driverRebindPoll)
	}
}

// interfaceDriverBound reports whether a kernel driver is bound to interface num
// right now, and whether that could be determined at all.
//
// An interface's sysfs directory is the device's own directory suffixed with
// ":<bConfigurationValue>.<interface>" -- /sys/bus/usb/devices/5-1.4.4:1.1 for
// interface 1 of a VFLEX in configuration 1 -- and a bound interface has a
// "driver" symlink inside it while an unbound one has none. The configuration
// number is whatever the device currently has selected and is not always
// readable (see Configuration), so the directory is globbed rather than assumed
// to be 1. Any match answers: sysfs only exposes interfaces of the active
// configuration, so at most one configuration's directories are present.
//
// "Cannot tell" is a distinct answer from "no driver" and every caller must
// treat it as such. A Device opened from a hand-built DeviceRef carries no
// SysPath at all, and a device unplugged mid-call takes its sysfs directory with
// it; neither is a driver that failed to bind.
func (d *Device) interfaceDriverBound(num int) (bound, known bool) {
	if d.ref.SysPath == "" {
		return false, false
	}
	dirs, err := filepath.Glob(fmt.Sprintf("%s:*.%d", d.ref.SysPath, num))
	if err != nil || len(dirs) == 0 {
		return false, false
	}
	for _, dir := range dirs {
		// Lstat, not Stat: the question is whether the symlink is there, not
		// whether whatever it points at can be reached.
		if _, err := os.Lstat(filepath.Join(dir, "driver")); err == nil {
			return true, true
		}
	}
	return false, true
}

// interfaceIoctl runs USBDEVFS_IOCTL, the wrapper that targets one interface
// with a nested request code.
func (d *Device) interfaceIoctl(num int, code uintptr) error {
	arg := usbdevfsIoctl{ifno: int32(num), ioctlCode: int32(code)}
	_, err := d.ioctl(ioctlIoctl, unsafe.Pointer(&arg), true)
	runtime.KeepAlive(&arg)
	return err
}

// ioctl issues one ioctl on the device fd and returns its non-negative result
// (the transferred byte count, for the transfer ioctls) or the raw error.
// Callers wrap errors with wrapErrno so the diagnostic operation string is
// formatted only when an ioctl actually fails.
//
// retryEINTR must be false for anything that moves data: retrying a transfer
// that the kernel may already have submitted could duplicate a write. It is
// safe for the idempotent management ioctls. In practice usbfs waits
// uninterruptibly, so EINTR is not expected either way.
//
// SyscallConn().Control is used rather than File.Fd() so that a concurrent
// Close cannot pull the descriptor out from under the syscall, and so the
// descriptor is not silently switched to blocking mode as a side effect.
func (d *Device) ioctl(req uintptr, arg unsafe.Pointer, retryEINTR bool) (int, error) {
	if d.ioctlFn != nil {
		return d.ioctlFn(req, arg, retryEINTR)
	}
	return d.syscallIoctl(req, arg, retryEINTR)
}

func (d *Device) syscallIoctl(req uintptr, arg unsafe.Pointer, retryEINTR bool) (int, error) {
	rc, err := d.f.SyscallConn()
	if err != nil {
		return 0, err
	}
	var (
		n     int
		errno syscall.Errno
	)
	if cerr := rc.Control(func(fd uintptr) {
		for {
			r1, _, e := unix.Syscall(unix.SYS_IOCTL, fd, req, uintptr(arg))
			n, errno = int(r1), e
			if e == unix.EINTR && retryEINTR {
				continue
			}
			return
		}
	}); cerr != nil {
		return 0, cerr
	}
	if errno != 0 {
		return 0, errno
	}
	return n, nil
}

// timeoutMs converts a caller timeout and a context deadline into the
// millisecond value usbfs wants, and reports a context that has already expired
// before anything is submitted.
func timeoutMs(ctx context.Context, timeout time.Duration) (uint32, error) {
	if err := ctx.Err(); err != nil {
		return 0, fmt.Errorf("usbfs: transfer not submitted: %w", err)
	}
	eff := timeout
	if dl, ok := ctx.Deadline(); ok {
		remaining := time.Until(dl)
		if remaining <= 0 {
			return 0, fmt.Errorf("usbfs: transfer not submitted: %w", context.DeadlineExceeded)
		}
		if eff <= 0 || remaining < eff {
			eff = remaining
		}
	}
	if eff <= 0 {
		eff = DefaultTimeout
	}
	// Clamp before rounding up so eff + (time.Millisecond - 1) cannot wrap
	// signed int64 and collapse to 1 ms.
	if eff >= time.Duration(maxTimeoutMs)*time.Millisecond {
		return maxTimeoutMs, nil
	}
	// Round up: a sub-millisecond budget must not become 0, which usbfs reads
	// as "block forever".
	ms := (int64(eff) + int64(time.Millisecond) - 1) / int64(time.Millisecond)
	if ms < 1 {
		ms = 1
	}
	if ms > maxTimeoutMs {
		ms = maxTimeoutMs
	}
	return uint32(ms), nil
}

// bufferPointer yields the pointer to hand the kernel plus the slice to keep
// alive across the syscall. A zero-length transfer is legal on the wire (a
// zero-length packet is a real USB event), so it gets a one-byte scratch
// buffer rather than a nil pointer.
func bufferPointer(b []byte) (unsafe.Pointer, []byte) {
	if len(b) == 0 {
		z := make([]byte, 1)
		return unsafe.Pointer(&z[0]), z
	}
	return unsafe.Pointer(&b[0]), b
}
