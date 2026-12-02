//go:build linux

package clipboard

import (
	"fmt"
	"sync"

	"github.com/jezek/xgb"
	"github.com/jezek/xgb/xproto"
)

// x11SelectionOwner owns the CLIPBOARD selection itself instead of shelling out
// to xclip. xclip cannot advertise the exact atom "text/uri-list" as an input
// target (it demotes that name to plain text), so file lists written through it
// were never visible to file managers such as Dolphin. Owning the selection also
// lets us serve several targets at once (uri-list + text fallbacks).
type x11SelectionOwner struct {
	conn   *xgb.Conn
	window xproto.Window

	atomClipboard xproto.Atom
	atomTargets   xproto.Atom
	atomTimestamp xproto.Atom
	atomMultiple  xproto.Atom

	mu      sync.RWMutex
	payload map[xproto.Atom][]byte
	owned   bool

	closeOnce sync.Once
	closed    chan struct{}
}

// newX11SelectionOwner connects to the display and creates the owner window.
func newX11SelectionOwner() (*x11SelectionOwner, error) {
	conn, err := xgb.NewConn()
	if err != nil {
		return nil, fmt.Errorf("connect to X display: %w", err)
	}
	setup := xproto.Setup(conn)
	if setup == nil || len(setup.Roots) == 0 {
		conn.Close()
		return nil, fmt.Errorf("X display has no screens")
	}
	screen := setup.Roots[0]
	window, err := xproto.NewWindowId(conn)
	if err != nil {
		conn.Close()
		return nil, fmt.Errorf("allocate X window id: %w", err)
	}
	if err := xproto.CreateWindowChecked(
		conn, screen.RootDepth, window, screen.Root,
		0, 0, 1, 1, 0, xproto.WindowClassInputOutput, screen.RootVisual, 0, nil,
	).Check(); err != nil {
		conn.Close()
		return nil, fmt.Errorf("create X window: %w", err)
	}

	owner := &x11SelectionOwner{
		conn:    conn,
		window:  window,
		closed:  make(chan struct{}),
		payload: map[xproto.Atom][]byte{},
	}
	for name, target := range map[string]*xproto.Atom{
		"CLIPBOARD": &owner.atomClipboard,
		"TARGETS":   &owner.atomTargets,
		"TIMESTAMP": &owner.atomTimestamp,
		"MULTIPLE":  &owner.atomMultiple,
	} {
		atom, err := internAtom(conn, name)
		if err != nil {
			conn.Close()
			return nil, err
		}
		*target = atom
	}
	go owner.loop()
	return owner, nil
}

func internAtom(conn *xgb.Conn, name string) (xproto.Atom, error) {
	reply, err := xproto.InternAtom(conn, false, uint16(len(name)), name).Reply()
	if err != nil {
		return 0, fmt.Errorf("intern atom %s: %w", name, err)
	}
	if reply == nil {
		return 0, fmt.Errorf("intern atom %s: empty reply", name)
	}
	return reply.Atom, nil
}

// set advertises the payload map (target name -> bytes) as the clipboard content.
func (o *x11SelectionOwner) set(payload map[string][]byte) error {
	atoms := make(map[xproto.Atom][]byte, len(payload))
	for name, data := range payload {
		atom, err := internAtom(o.conn, name)
		if err != nil {
			return err
		}
		atoms[atom] = data
	}
	o.mu.Lock()
	o.payload = atoms
	o.mu.Unlock()
	if err := xproto.SetSelectionOwnerChecked(o.conn, o.window, o.atomClipboard, xproto.TimeCurrentTime).Check(); err != nil {
		return fmt.Errorf("set selection owner: %w", err)
	}
	o.mu.Lock()
	o.owned = true
	o.mu.Unlock()
	return nil
}

// owns reports whether this process currently owns the clipboard selection.
func (o *x11SelectionOwner) owns() bool {
	o.mu.RLock()
	defer o.mu.RUnlock()
	return o.owned
}

func (o *x11SelectionOwner) loop() {
	for {
		event, err := o.conn.WaitForEvent()
		if err != nil {
			return
		}
		if event == nil {
			select {
			case <-o.closed:
				return
			default:
				continue
			}
		}
		switch ev := event.(type) {
		case xproto.SelectionRequestEvent:
			o.handleRequest(ev)
		case xproto.SelectionClearEvent:
			o.mu.Lock()
			o.owned = false
			o.mu.Unlock()
		}
	}
}

func (o *x11SelectionOwner) handleRequest(ev xproto.SelectionRequestEvent) {
	property := ev.Property
	if property == 0 {
		property = ev.Target
	}
	notify := func(sent bool) {
		o.sendSelectionNotify(ev, property, sent)
	}

	o.mu.RLock()
	payload := o.payload
	o.mu.RUnlock()

	switch ev.Target {
	case o.atomTargets:
		targets := make([]byte, 0, 4*len(payload)+8)
		appendAtom := func(atom xproto.Atom) {
			targets = append(targets,
				byte(atom), byte(atom>>8), byte(atom>>16), byte(atom>>24))
		}
		appendAtom(o.atomTargets)
		appendAtom(o.atomTimestamp)
		for atom := range payload {
			appendAtom(atom)
		}
		if err := xproto.ChangePropertyChecked(
			o.conn, xproto.PropModeReplace, ev.Requestor, property,
			xproto.AtomAtom, 32, uint32(len(targets)/4), targets,
		).Check(); err != nil {
			notify(false)
			return
		}
		notify(true)
	case o.atomTimestamp:
		value := make([]byte, 4) // CurrentTime
		if err := xproto.ChangePropertyChecked(
			o.conn, xproto.PropModeReplace, ev.Requestor, property,
			xproto.AtomInteger, 32, 1, value,
		).Check(); err != nil {
			notify(false)
			return
		}
		notify(true)
	case o.atomMultiple:
		// MULTIPLE is optional; refusing is ICCCM compliant.
		notify(false)
	default:
		data, ok := payload[ev.Target]
		if !ok {
			notify(false)
			return
		}
		if err := xproto.ChangePropertyChecked(
			o.conn, xproto.PropModeReplace, ev.Requestor, property,
			ev.Target, 8, uint32(len(data)), data,
		).Check(); err != nil {
			notify(false)
			return
		}
		notify(true)
	}
}

func (o *x11SelectionOwner) sendSelectionNotify(ev xproto.SelectionRequestEvent, property xproto.Atom, sent bool) {
	event := xproto.SelectionNotifyEvent{
		Time:      ev.Time,
		Requestor: ev.Requestor,
		Selection: ev.Selection,
		Target:    ev.Target,
		Property:  property,
	}
	if !sent {
		event.Property = 0
	}
	_ = xproto.SendEvent(o.conn, false, ev.Requestor, 0, string(event.Bytes())).Check()
}

func (o *x11SelectionOwner) Close() {
	o.closeOnce.Do(func() {
		close(o.closed)
		_ = xproto.DestroyWindow(o.conn, o.window).Check()
		o.conn.Close()
	})
}
