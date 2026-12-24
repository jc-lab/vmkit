//go:build windows

package hyperv

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"slices"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"github.com/jc-lab/vmkit/vm"
	"golang.org/x/sys/windows"
)

var (
	wevtapi          = windows.NewLazySystemDLL("wevtapi.dll")
	procQuery        = wevtapi.NewProc("EvtQuery")
	procNext         = wevtapi.NewProc("EvtNext")
	procRender       = wevtapi.NewProc("EvtRender")
	procClose        = wevtapi.NewProc("EvtClose")
	procOpenMetadata = wevtapi.NewProc("EvtOpenPublisherMetadata")
	procFormat       = wevtapi.NewProc("EvtFormatMessage")
)

const (
	workerLog     = "Microsoft-Windows-Hyper-V-Worker-Admin"
	managementLog = "Microsoft-Windows-Hyper-V-VMMS-Admin"
)

// loggedEvent is the XML of an event.
type loggedEvent struct {
	System struct {
		Provider struct {
			Name string `xml:",attr"`
		}
		EventID     int
		Level       int
		TimeCreated struct {
			SystemTime time.Time `xml:",attr"`
		}
	}
	xml, message string
}

// readEvents returns the events of logs that match an XPath expression and
// contain a text.
func readEvents(ctx context.Context, logs []string, xpath, contains string) ([]loggedEvent, error) {
	var q strings.Builder
	q.WriteString(`<QueryList><Query Id="0">`)
	for _, l := range logs {
		// The parser of the event log does not know &#39;, which package xml writes.
		fmt.Fprintf(&q, `<Select Path="%s">%s</Select>`, l, strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace(xpath))
	}
	q.WriteString(`</Query></QueryList>`)
	text, err := windows.UTF16PtrFromString(q.String())
	if err != nil {
		return nil, err
	}
	set, _, err := procQuery.Call(0, 0, uintptr(unsafe.Pointer(text)), 0x1|0x100 /* channels, oldest first */)
	if set == 0 {
		return nil, fmt.Errorf("event log: %w", err)
	}
	defer procClose.Call(set)
	publishers := map[string]uintptr{}
	defer func() {
		for _, p := range publishers {
			if p != 0 {
				procClose.Call(p)
			}
		}
	}()
	var out []loggedEvent
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var h uintptr
		var n uint32
		if ok, _, err := procNext.Call(set, 1, uintptr(unsafe.Pointer(&h)), 0xffffffff, 0, uintptr(unsafe.Pointer(&n))); ok == 0 {
			if errors.Is(err, windows.ERROR_NO_MORE_ITEMS) {
				return out, nil
			}
			return nil, fmt.Errorf("event log: %w", err)
		}
		e, err := readEvent(h, contains, publishers)
		procClose.Call(h)
		if err != nil {
			return nil, fmt.Errorf("event log: %w", err)
		}
		if e != nil {
			out = append(out, *e)
		}
	}
}

// readEvent returns nil if the event does not contain the text.
func readEvent(h uintptr, contains string, publishers map[string]uintptr) (*loggedEvent, error) {
	var e loggedEvent
	var err error
	e.xml, err = grow(func(buf []uint16, used *uint32) (uintptr, error) {
		var count uint32
		ok, _, err := procRender.Call(0, h, 1 /* XML */, uintptr(2*len(buf)), uintptr(unsafe.Pointer(&buf[0])), uintptr(unsafe.Pointer(used)), uintptr(unsafe.Pointer(&count)))
		*used = (*used + 1) / 2 // bytes
		return ok, err
	})
	if err != nil {
		return nil, err
	}
	if !strings.Contains(strings.ToLower(e.xml), strings.ToLower(contains)) {
		return nil, nil
	}
	if err := xml.Unmarshal([]byte(e.xml), &e); err != nil {
		return nil, err
	}
	name := e.System.Provider.Name
	pub, ok := publishers[name]
	if !ok {
		n, err := windows.UTF16PtrFromString(name)
		if err != nil {
			return nil, err
		}
		pub, _, _ = procOpenMetadata.Call(0, uintptr(unsafe.Pointer(n)), 0, 0, 0)
		publishers[name] = pub
	}
	if pub != 0 {
		e.message, err = grow(func(buf []uint16, used *uint32) (uintptr, error) {
			ok, _, err := procFormat.Call(pub, h, 0, 0, 0, 1 /* the message */, uintptr(len(buf)), uintptr(unsafe.Pointer(&buf[0])), uintptr(unsafe.Pointer(used)))
			return ok, err
		})
	}
	if pub == 0 || err != nil { // its description is missing
		e.message = e.xml
	}
	return &e, nil
}

// grow calls f with a buffer that is large enough. f sets the size in
// characters.
func grow(f func(buf []uint16, used *uint32) (uintptr, error)) (string, error) {
	buf := make([]uint16, 2048)
	for {
		var used uint32
		ok, err := f(buf, &used)
		if ok != 0 {
			return syscall.UTF16ToString(buf), nil
		}
		if !errors.Is(err, windows.ERROR_INSUFFICIENT_BUFFER) || int(used) <= len(buf) {
			return "", err
		}
		buf = make([]uint16, used)
	}
}

// eventTime is a time for XPath.
func eventTime(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.0000000Z") }

// Events reads the logs of Hyper-V's worker and management service.
func (m *Machine) Events(ctx context.Context, from, to time.Time) ([]vm.Event, error) {
	raw, err := readEvents(ctx, []string{workerLog, managementLog},
		fmt.Sprintf("*[System[(Level=1 or Level=2 or Level=3) and TimeCreated[@SystemTime>='%s' and @SystemTime<='%s']]]", eventTime(from), eventTime(to)), m.id)
	if err != nil {
		return nil, fmt.Errorf("events of %s: %w", m.name, err)
	}
	var out []vm.Event
	for _, e := range raw {
		out = append(out, vm.Event{Time: e.System.TimeCreated.SystemTime, ID: e.System.EventID, Message: strings.TrimSpace(e.message),
			Level: map[int]string{1: "critical", 2: "error", 3: "warning"}[e.System.Level]})
	}
	slices.SortStableFunc(out, func(a, b vm.Event) int { return a.Time.Compare(b.Time) })
	return out, nil
}

// Restarts counts event 18514, which the worker logs when the guest restarts.
func (m *Machine) Restarts(ctx context.Context, since time.Time) (int, error) {
	l, err := readEvents(ctx, []string{workerLog}, fmt.Sprintf("*[System[EventID=18514 and TimeCreated[@SystemTime>='%s']]]", eventTime(since)), m.id)
	if err != nil {
		return 0, fmt.Errorf("restarts of %s: %w", m.name, err)
	}
	return len(l), nil
}
