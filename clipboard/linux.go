//go:build linux

package clipboard

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"clipboard-sync/protocol"
)

type linuxClipboard struct {
	pollInterval time.Duration
	backend      linuxBackend
	fileFormat   string
	last         string
	// nativeFormats caches the clipboard targets of the last read so the update
	// message can advertise what the source actually had.
	nativeFormats []string
	// x11 owns the CLIPBOARD selection directly (see x11owner_linux.go). xclip
	// cannot advertise "text/uri-list", which broke file paste in KDE/Dolphin.
	x11 *x11SelectionOwner
}

// ensureX11Owner lazily creates the X11 selection owner used for file lists.
func (c *linuxClipboard) ensureX11Owner() *x11SelectionOwner {
	if c.backend != backendXclip {
		return nil
	}
	if c.x11 != nil {
		return c.x11
	}
	owner, err := newX11SelectionOwner()
	if err != nil {
		fmt.Fprintf(os.Stderr, "clipboard-sync: x11 selection owner unavailable, falling back to xclip: %v\n", err)
		return nil
	}
	c.x11 = owner
	return owner
}

// NativeFormats implements clipboard.NativeFormatReporter.
func (c *linuxClipboard) NativeFormats() []string {
	return append([]string(nil), c.nativeFormats...)
}

type linuxBackend int

const (
	backendXclip linuxBackend = iota
	backendWayland
)

// Clipboard helpers (xclip / wl-paste) talk to whatever application currently
// owns the selection. A wedged owner never answers a conversion request and
// xclip then blocks forever, which used to freeze the whole clipboard watcher
// (the agent silently stopped publishing until it was restarted). Every query
// therefore runs under a hard timeout and the helper is killed when it fires.
const (
	clipboardQueryTimeout   = 3 * time.Second
	clipboardPayloadTimeout = 20 * time.Second
)

func runClipboardCommand(timeout time.Duration, name string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, name, args...).Output()
	if ctx.Err() == context.DeadlineExceeded {
		return nil, fmt.Errorf("clipboard command %s %s timed out after %s", name, strings.Join(args, " "), timeout)
	}
	return out, err
}

// startClipboardOwner launches the helper that owns the selection (xclip /
// wl-copy). It deliberately has NO timeout: these processes must stay alive for
// as long as the clipboard content is needed, and killing them after a few
// seconds made file/image content silently vanish from the clipboard.
func startClipboardOwner(name string, args []string, data []byte) error {
	cmd := exec.Command(name, args...)
	cmd.Stdin = bytes.NewReader(data)
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() { _ = cmd.Wait() }()
	return nil
}

func New(pollInterval time.Duration, fileFormat string) (Clipboard, error) {
	backend, err := detectLinuxBackend()
	if err != nil {
		return nil, err
	}
	return &linuxClipboard{pollInterval: pollInterval, backend: backend, fileFormat: fileFormat}, nil
}

func (c *linuxClipboard) Read() (Data, error) {
	hasText, hasImage := c.detectClipboardKinds()
	if hasText {
		text, err := c.readText()
		if err == nil {
			if marker, ok := protocol.DecodeRemoteMarker(text); ok {
				data := Data{Type: DataTypeRemote, Text: text, RemoteMarker: &marker}
				data.Fingerprint = Fingerprint(data)
				return data, nil
			}
			if files, ok := textFileList(text); ok {
				data := Data{Type: DataTypeFiles, Files: files}
				data.Fingerprint = Fingerprint(data)
				return data, nil
			}
			if text != "" {
				data := Data{Type: DataTypeText, Text: text}
				data.Fingerprint = Fingerprint(data)
				return data, nil
			}
		}
	}
	files, err := c.readFiles()
	if err == nil && len(files) > 0 {
		data := Data{Type: DataTypeFiles, Files: files}
		data.Fingerprint = Fingerprint(data)
		return data, nil
	}
	image, mime, err := c.readImage()
	if err == nil && len(image) > 0 {
		data := Data{Type: DataTypeImage, Image: image, ImageMIME: mime}
		data.Fingerprint = Fingerprint(data)
		return data, nil
	}
	if !hasText && hasImage {
		return Data{}, err
	}
	text, err := c.readText()
	if err != nil {
		return Data{}, err
	}
	data := Data{Type: DataTypeText, Text: text}
	data.Fingerprint = Fingerprint(data)
	return data, nil
}

func textFileList(text string) ([]string, bool) {
	firstLine, _, _ := strings.Cut(text, "\n")
	firstLine = strings.TrimSpace(firstLine)
	if !strings.EqualFold(firstLine, "copy") && !strings.EqualFold(firstLine, "cut") && !strings.HasPrefix(firstLine, "file://") {
		return nil, false
	}
	files, err := parseClipboardFileList(text)
	return files, err == nil && len(files) > 0
}

func (c *linuxClipboard) Write(data Data) error {
	switch data.Type {
	case DataTypeText:
		return c.writeText(data.Text)
	case DataTypeRemote:
		if data.RemoteMarker == nil {
			return fmt.Errorf("remote marker is nil")
		}
		encoded, err := protocol.EncodeRemoteMarker(*data.RemoteMarker)
		if err != nil {
			return err
		}
		return c.writeText(encoded)
	case DataTypeFiles:
		return c.writeFiles(data.Files)
	case DataTypeImage:
		return c.writeImage(data.Image, data.ImageMIME)
	default:
		return fmt.Errorf("unsupported clipboard data type: %s", data.Type)
	}
}

func (c *linuxClipboard) Watch(out chan Data) {
	go func() {
		var lastTimeoutLog time.Time
		for {
			data, err := c.Read()
			if err == nil && !data.Empty() && data.Fingerprint != "" && data.Fingerprint != c.last {
				c.last = data.Fingerprint
				out <- data
			}
			// A timed out read means a clipboard owner stopped answering. Say so
			// once in a while instead of silently going quiet for hours.
			if err != nil && strings.Contains(err.Error(), "timed out") && time.Since(lastTimeoutLog) > time.Minute {
				lastTimeoutLog = time.Now()
				fmt.Fprintf(os.Stderr, "clipboard read skipped: %v\n", err)
			}
			time.Sleep(c.pollInterval)
		}
	}()
}

func detectLinuxBackend() (linuxBackend, error) {
	if shouldUseWayland(os.Getenv("XDG_SESSION_TYPE"), os.Getenv("WAYLAND_DISPLAY")) {
		if _, err := exec.LookPath("wl-paste"); err != nil {
			return 0, fmt.Errorf("wayland clipboard backend requires wl-paste: %w", err)
		}
		if _, err := exec.LookPath("wl-copy"); err != nil {
			return 0, fmt.Errorf("wayland clipboard backend requires wl-copy: %w", err)
		}
		return backendWayland, nil
	}
	if _, err := exec.LookPath("xclip"); err == nil {
		return backendXclip, nil
	}
	return 0, fmt.Errorf("x11 clipboard backend requires xclip")
}

func splitClipboardTargets(payload string) []string {
	fields := strings.FieldsFunc(payload, func(r rune) bool {
		return r == '\n' || r == '\r' || r == '\t' || r == ' '
	})
	if len(fields) > 64 {
		fields = fields[:64]
	}
	return fields
}

func shouldUseWayland(sessionType string, waylandDisplay string) bool {
	return strings.EqualFold(sessionType, "wayland") || waylandDisplay != ""
}

func (c *linuxClipboard) readText() (string, error) {
	var (
		out []byte
		err error
	)
	if c.backend == backendWayland {
		out, err = runClipboardCommand(clipboardPayloadTimeout, "wl-paste", "--no-newline")
	} else {
		out, err = runClipboardCommand(clipboardPayloadTimeout, "xclip", "-selection", "clipboard", "-o")
	}
	if err != nil {
		return "", fmt.Errorf("read clipboard text: %w", err)
	}
	return string(out), nil
}

func (c *linuxClipboard) readFiles() ([]string, error) {
	content, err := c.readFileListPayload()
	if err != nil {
		return nil, err
	}
	return parseClipboardFileList(content)
}

func (c *linuxClipboard) readFileListPayload() (string, error) {
	if c.backend == backendWayland {
		mimeTypes, err := runClipboardCommand(clipboardQueryTimeout, "wl-paste", "--list-types")
		if err != nil {
			return "", fmt.Errorf("list clipboard mime types: %w", err)
		}
		for _, mime := range []string{"text/uri-list", "x-special/gnome-copied-files"} {
			if bytes.Contains(mimeTypes, []byte(mime)) {
				out, err := runClipboardCommand(clipboardPayloadTimeout, "wl-paste", "--type", mime, "--no-newline")
				if err != nil {
					return "", fmt.Errorf("read clipboard mime %s: %w", mime, err)
				}
				return string(out), nil
			}
		}
		if payload, ok := c.readNautilusClipboardText(); ok {
			return payload, nil
		}
		return "", errors.New("no file mime type in clipboard")
	}

	for _, target := range []string{"x-special/gnome-copied-files", "text/uri-list"} {
		out, err := runClipboardCommand(clipboardPayloadTimeout, "xclip", "-selection", "clipboard", "-t", target, "-o")
		if err == nil && len(out) > 0 {
			return string(out), nil
		}
	}
	if payload, ok := c.readNautilusClipboardText(); ok {
		return payload, nil
	}
	return "", errors.New("no file payload in clipboard")
}

// readNautilusClipboardText reads a text target and returns it when it carries
// an "x-special/" file list (the nautilus-clipboard / gnome-copied-files text
// form). This is a fallback so that clipboards owned by GTK programs — which
// only expose text targets — are still recognised as file lists, letting our
// own GTK file writes round-trip back as files and avoid an echo loop.
func (c *linuxClipboard) readNautilusClipboardText() (string, bool) {
	var candidates []string
	if c.backend == backendWayland {
		mimeTypes, err := runClipboardCommand(clipboardQueryTimeout, "wl-paste", "--list-types")
		if err != nil {
			return "", false
		}
		for _, target := range []string{"text/plain;charset=utf-8", "text/plain", "UTF8_STRING"} {
			if bytes.Contains(mimeTypes, []byte(target)) {
				candidates = append(candidates, target)
			}
		}
	} else {
		candidates = []string{"text/plain;charset=utf-8", "text/plain", "UTF8_STRING"}
	}
	for _, target := range candidates {
		var (
			out []byte
			err error
		)
		if c.backend == backendWayland {
			out, err = runClipboardCommand(clipboardPayloadTimeout, "wl-paste", "--type", target, "--no-newline")
		} else {
			out, err = runClipboardCommand(clipboardPayloadTimeout, "xclip", "-selection", "clipboard", "-t", target, "-o")
		}
		if err != nil || len(out) == 0 {
			continue
		}
		if s := string(out); strings.Contains(s, "x-special/") {
			return s, true
		}
	}
	return "", false
}

func parseClipboardFileList(payload string) ([]string, error) {
	var files []string
	scanner := bufio.NewScanner(strings.NewReader(payload))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.EqualFold(line, "copy") || strings.EqualFold(line, "cut") {
			continue
		}
		if strings.HasPrefix(line, "file://") {
			path, err := fileURIToPath(line)
			if err != nil {
				return nil, err
			}
			files = append(files, path)
			continue
		}
		if filepath.IsAbs(line) {
			files = append(files, line)
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("scan file list: %w", err)
	}
	for _, path := range files {
		if _, err := os.Stat(path); err != nil {
			return nil, fmt.Errorf("stat %s: %w", path, err)
		}
	}
	return files, nil
}

func (c *linuxClipboard) writeText(text string) error {
	if c.backend == backendWayland {
		cmd := exec.Command("wl-copy")
		cmd.Stdin = strings.NewReader(text)
		if output, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("write wayland clipboard text: %w: %s", err, strings.TrimSpace(string(output)))
		}
		return nil
	}
	cmd := exec.Command("xclip", "-selection", "clipboard")
	cmd.Stdin = strings.NewReader(text)
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start xclip clipboard writer: %w", err)
	}
	go func() { _ = cmd.Wait() }()
	return nil
}

func (c *linuxClipboard) writeFiles(files []string) error {
	if len(files) == 0 {
		return fmt.Errorf("no files to write")
	}
	for _, path := range files {
		if _, err := os.Stat(path); err != nil {
			return fmt.Errorf("stat %s: %w", path, err)
		}
	}
	mime, payload := fileClipboardPayload(c.fileFormat, files)
	if c.backend == backendWayland {
		if err := startClipboardOwner("wl-copy", []string{"--type", mime}, []byte(payload)); err != nil {
			return fmt.Errorf("write file clipboard %s: %w", mime, err)
		}
		return nil
	}
	if owner := c.ensureX11Owner(); owner != nil {
		// Serve every target a file manager may ask for: the exact ICCCM atom
		// "text/uri-list", the GNOME flavour, and text fallbacks so that pasting
		// into a text field still yields something sensible.
		uris := strings.Join(fileURIs(files), "\n") + "\n"
		targets := map[string][]byte{
			"text/uri-list":            []byte(uris),
			"text/plain":               []byte(uris),
			"text/plain;charset=utf-8": []byte(uris),
			"UTF8_STRING":              []byte(uris),
			"STRING":                   []byte(uris),
		}
		targets[mime] = []byte(payload)
		if mime != "text/uri-list" {
			targets["text/uri-list"] = []byte(uris)
		}
		if err := owner.set(targets); err != nil {
			fmt.Fprintf(os.Stderr, "clipboard-sync: x11 selection write failed, falling back to xclip: %v\n", err)
		} else {
			return nil
		}
	}
	if err := startClipboardOwner("xclip", []string{"-selection", "clipboard", "-t", mime}, []byte(payload)); err != nil {
		return fmt.Errorf("write file clipboard %s: %w", mime, err)
	}
	return nil
}

func fileURIs(files []string) []string {
	uris := make([]string, 0, len(files))
	for _, path := range files {
		uris = append(uris, pathToFileURI(path))
	}
	return uris
}

func fileClipboardPayload(fileFormat string, files []string) (string, string) {
	lines := make([]string, 0, len(files))
	for _, path := range files {
		lines = append(lines, pathToFileURI(path))
	}
	if fileFormat == "gnome" {
		// Preserve the historical Nautilus payload exactly: unlike uri-list,
		// the private GNOME format has no trailing newline after its last URI.
		return "x-special/gnome-copied-files", "copy\n" + strings.Join(lines, "\n")
	}
	return "text/uri-list", strings.Join(lines, "\n") + "\n"
}

func pathToFileURI(path string) string {
	return (&url.URL{Scheme: "file", Path: path}).String()
}

func fileURIToPath(uri string) (string, error) {
	parsed, err := url.Parse(uri)
	if err != nil {
		return "", fmt.Errorf("parse file uri %q: %w", uri, err)
	}
	if parsed.Scheme != "file" {
		return "", fmt.Errorf("unsupported uri scheme: %s", parsed.Scheme)
	}
	if parsed.Host != "" && parsed.Host != "localhost" {
		return "", fmt.Errorf("unsupported file uri host: %s", parsed.Host)
	}
	return parsed.Path, nil
}

func (c *linuxClipboard) readImage() ([]byte, string, error) {
	if c.backend == backendWayland {
		mimeTypes, err := runClipboardCommand(clipboardQueryTimeout, "wl-paste", "--list-types")
		if err != nil {
			return nil, "", fmt.Errorf("list clipboard mime types: %w", err)
		}
		for _, mime := range []string{"image/png", "image/bmp"} {
			if bytes.Contains(mimeTypes, []byte(mime)) {
				out, err := runClipboardCommand(clipboardPayloadTimeout, "wl-paste", "--type", mime)
				if err != nil {
					return nil, "", fmt.Errorf("read clipboard image %s: %w", mime, err)
				}
				return out, mime, nil
			}
		}
		return nil, "", errors.New("no image mime type in clipboard")
	}
	for _, mime := range []string{"image/png", "image/bmp"} {
		out, err := runClipboardCommand(clipboardPayloadTimeout, "xclip", "-selection", "clipboard", "-t", mime, "-o")
		if err == nil && len(out) > 0 {
			return out, mime, nil
		}
	}
	return nil, "", errors.New("no image payload in clipboard")
}

func (c *linuxClipboard) writeImage(image []byte, mime string) error {
	if len(image) == 0 {
		return fmt.Errorf("image payload is empty")
	}
	if mime == "" {
		mime = "image/png"
	}
	if c.backend == backendWayland {
		if err := startClipboardOwner("wl-copy", []string{"--type", mime}, image); err != nil {
			return fmt.Errorf("write wayland image: %w", err)
		}
		return nil
	}
	if err := startClipboardOwner("xclip", []string{"-selection", "clipboard", "-t", mime}, image); err != nil {
		return fmt.Errorf("write xclip image: %w", err)
	}
	return nil
}

func (c *linuxClipboard) detectClipboardKinds() (hasText bool, hasImage bool) {
	if c.backend == backendWayland {
		mimeTypes, err := runClipboardCommand(clipboardQueryTimeout, "wl-paste", "--list-types")
		if err != nil {
			return true, false
		}
		mimeText := string(mimeTypes)
		c.nativeFormats = splitClipboardTargets(mimeText)
		return strings.Contains(mimeText, "text/plain") || strings.Contains(mimeText, "UTF8_STRING") || strings.Contains(mimeText, "STRING"),
			strings.Contains(mimeText, "image/png") || strings.Contains(mimeText, "image/bmp")
	}
	out, err := runClipboardCommand(clipboardQueryTimeout, "xclip", "-selection", "clipboard", "-t", "TARGETS", "-o")
	if err != nil {
		return true, false
	}
	targets := string(out)
	c.nativeFormats = splitClipboardTargets(targets)
	return strings.Contains(targets, "text/plain") || strings.Contains(targets, "UTF8_STRING") || strings.Contains(targets, "STRING"),
		strings.Contains(targets, "image/png") || strings.Contains(targets, "image/bmp")
}
