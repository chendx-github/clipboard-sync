package clipboard

import "clipboard-sync/protocol"

type DataType string

const (
	DataTypeText   DataType = protocol.TypeText
	DataTypeFiles  DataType = protocol.TypeFile
	DataTypeImage  DataType = protocol.TypeImage
	DataTypeRemote DataType = "remote-file"
	// DataTypeOpaque marks local clipboard payloads this agent must not touch:
	// rich application data (Office slides, objects, metafiles, RTF/HTML). Such
	// payloads cannot be re-created faithfully, and reading them forces the
	// owning application to render into our process, which breaks its own
	// copy/paste. They are neither published nor overwritten.
	DataTypeOpaque DataType = "opaque"
	// DataTypeRaw carries only the native format names of a payload we did not
	// materialise (a slide, an OLE object, ...). Receivers decide what to do
	// with it; the source never filters.
	DataTypeRaw DataType = "raw"
)

type Data struct {
	Type         DataType
	Text         string
	Files        []string
	Image        []byte
	ImageMIME    string
	RemoteMarker *protocol.RemoteClipboardMarker
	Fingerprint  string
	// OriginToken and OriginDevice identify content that was written to the
	// local clipboard by this agent after receiving it from a remote device.
	// They are intentionally NOT part of Fingerprint (which stays content-only
	// so Linux byte-preserving dedup keeps working). Clipboard writers use them
	// to stamp a private provenance marker so the local watcher can recognise
	// agent-written remote content and never re-broadcast it.
	OriginToken  string
	OriginDevice string
	// NativeFormats lists the clipboard format names the content had at the
	// source, so receivers can filter or (same OS) fetch the original payload.
	NativeFormats []string
}

type Clipboard interface {
	Read() (Data, error)
	Write(Data) error
	Watch(chan Data)
}

// LocalContentGuard is implemented by clipboards that can tell whether the
// current local content belongs to a rich application payload (Office slides,
// embedded objects, ...). The agent then leaves that content alone instead of
// replacing it with remote data.
type LocalContentGuard interface {
	LocalContentProtected() bool
}

var pendingNotifier func(string)
var triggerHandler func()

// SetTriggerHandler installs the callback invoked by the paste trigger (the
// Windows Ctrl+Alt+V hotkey). Other platforms trigger through `agent paste`.
func SetTriggerHandler(fn func()) {
	triggerHandler = fn
}

func invokeTrigger() {
	if triggerHandler != nil {
		go triggerHandler()
	}
}

// SetPendingNotifier installs a callback used to tell the user that a remote
// clipboard item is waiting (tray balloon, overlay, ...). Backends may install
// one; without it the notification is simply skipped.
func SetPendingNotifier(fn func(string)) {
	pendingNotifier = fn
}

// NotifyPendingItem informs the user that a remote clipboard item is pending.
func NotifyPendingItem(description string) {
	if pendingNotifier != nil {
		pendingNotifier(description)
	}
}

// NativeFormatReporter is implemented by clipboards that can describe the
// native clipboard formats of the last read, e.g. ["CF_UNICODETEXT", "HTML Format"].
type NativeFormatReporter interface {
	NativeFormats() []string
}

func (d Data) Empty() bool {
	switch d.Type {
	case DataTypeText:
		return d.Text == ""
	case DataTypeFiles:
		return len(d.Files) == 0
	case DataTypeImage:
		return len(d.Image) == 0
	case DataTypeRemote:
		return d.RemoteMarker == nil
	case DataTypeOpaque:
		return true
	case DataTypeRaw:
		return len(d.NativeFormats) == 0
	default:
		return true
	}
}
