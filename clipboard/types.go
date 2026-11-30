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
	default:
		return true
	}
}
