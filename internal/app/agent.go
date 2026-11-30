package app

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"runtime"
	"strings"
	"sync"
	"time"

	"clipboard-sync/cache"
	"clipboard-sync/chunk"
	"clipboard-sync/clipboard"
	"clipboard-sync/internal/config"
	"clipboard-sync/internal/presenter"
	"clipboard-sync/mq"
	"clipboard-sync/protocol"
	"clipboard-sync/transfer"
)

type Agent struct {
	deviceID      string
	config        config.Config
	clipboard     clipboard.Clipboard
	mq            *mq.Client
	store         *cache.Store
	tokenManager  *transfer.TokenManager
	imageTokens   *transfer.ImageTokenManager
	sender        *transfer.Sender
	imageSender   *transfer.ImageSender
	receiver      *chunk.Receiver
	imageReceiver *chunk.ImageReceiver
	presenter     presenter.Presenter
	logger        *slog.Logger
	suppressUntil time.Time
	mu            sync.Mutex
	presenterMu   sync.Mutex
	lastSeen      string
	requested     map[string]struct{}
	// pending holds the newest remote clipboard item when auto_apply is off.
	// Nothing is written to the local clipboard until the user triggers paste.
	pendingMu sync.Mutex
	pending   *protocol.ClipboardUpdateMessage
}

func NewAgent(deviceID string, cfg config.Config, clip clipboard.Clipboard, mqClient *mq.Client, store *cache.Store, logger *slog.Logger) *Agent {
	agent := &Agent{
		deviceID:     deviceID,
		config:       cfg,
		clipboard:    clip,
		mq:           mqClient,
		store:        store,
		tokenManager: transfer.NewTokenManager(cfg.TokenTTLDuration()),
		imageTokens:  transfer.NewImageTokenManager(cfg.TokenTTLDuration()),
		logger:       logger,
		requested:    map[string]struct{}{},
	}
	agent.sender = transfer.NewSender(cfg.GroupID, cfg.ChunkSize, mqClient, logger, deviceID)
	agent.imageSender = transfer.NewImageSender(cfg.GroupID, cfg.ChunkSize, mqClient, deviceID)
	agent.receiver = chunk.NewReceiver(cfg.DownloadDir, agent)
	agent.imageReceiver = chunk.NewImageReceiver(cfg.DownloadDir, agent)
	var presenterErr error
	agent.presenter, presenterErr = presenter.New(cfg.MountDir, agent)
	if presenterErr != nil {
		logger.Warn("presenter disabled", "error", presenterErr)
	}
	return agent
}

func (a *Agent) Close() {
	a.tokenManager.Close()
	a.imageTokens.Close()
	a.receiver.Close()
	a.imageReceiver.Close()
	if a.presenter != nil {
		_ = a.presenter.Close()
	}
	a.mq.Close()
}

func (a *Agent) Start(ctx context.Context) error {
	if err := a.subscribe(); err != nil {
		return err
	}
	clipboard.SetTriggerHandler(func() {
		if err := a.ApplyPending(); err != nil {
			a.logger.Warn("paste trigger: nothing applied", "error", err)
			return
		}
	})
	watchCh := make(chan clipboard.Data, 8)
	a.clipboard.Watch(watchCh)
	go a.ServeControl(ctx)
	a.logger.Info("agent started", "device_id", a.deviceID, "auto_apply", a.config.AutoApply)
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case data := <-watchCh:
			if err := a.handleLocalClipboard(ctx, data); err != nil {
				a.logger.Error("handle local clipboard failed", "error", err)
			}
		}
	}
}

func (a *Agent) subscribe() error {
	if err := a.mq.Subscribe(protocol.TopicClipboardUpdate, a.onClipboardUpdate); err != nil {
		return err
	}
	if err := a.mq.Subscribe(protocol.TopicClipboardRequest, a.onClipboardRequest); err != nil {
		return err
	}
	if err := a.mq.Subscribe(protocol.TopicFileChunk, a.onFileChunk); err != nil {
		return err
	}
	if err := a.mq.Subscribe(protocol.TopicFileComplete, a.onFileComplete); err != nil {
		return err
	}
	if err := a.mq.Subscribe(protocol.TopicImageChunk, a.onImageChunk); err != nil {
		return err
	}
	if err := a.mq.Subscribe(protocol.TopicImageComplete, a.onImageComplete); err != nil {
		return err
	}
	if err := a.mq.Subscribe(protocol.TopicTransferError, a.onTransferError); err != nil {
		return err
	}
	return nil
}

func (a *Agent) handleLocalClipboard(ctx context.Context, data clipboard.Data) error {
	if data.Empty() {
		return nil
	}

	a.mu.Lock()
	if time.Now().Before(a.suppressUntil) {
		a.mu.Unlock()
		return nil
	}
	if data.Fingerprint != "" && data.Fingerprint == a.lastSeen {
		a.mu.Unlock()
		return nil
	}
	a.lastSeen = data.Fingerprint
	a.mu.Unlock()

	switch data.Type {
	case clipboard.DataTypeText:
		return a.publishText(data.Text)
	case clipboard.DataTypeFiles:
		if a.presenter != nil && a.presenter.IsManagedPaths(data.Files) {
			return nil
		}
		return a.publishFiles(data.Files)
	case clipboard.DataTypeImage:
		a.logger.Info("local image clipboard detected", "mime", data.ImageMIME, "size", len(data.Image))
		return a.publishImage(data.Image, data.ImageMIME)
	case clipboard.DataTypeRaw:
		return a.publishRaw(data.NativeFormats)
	case clipboard.DataTypeOpaque:
		// Rich application payload (Office slide, embedded object, RTF/HTML,
		// metafile): not ours to sync.
		return nil
	case clipboard.DataTypeRemote:
		if data.RemoteMarker != nil {
			a.logger.Debug("skipping remote-origin clipboard content", "source", data.RemoteMarker.SourceDevice, "token", data.RemoteMarker.Token)
		}
		return nil
	default:
		return fmt.Errorf("unsupported clipboard type: %s", data.Type)
	}
}

// nativeFormats reports the clipboard formats of the last local read, if the
// backend can describe them. Published with every update so receivers, not the
// source, decide what they can represent.
func (a *Agent) nativeFormats() []string {
	if reporter, ok := a.clipboard.(clipboard.NativeFormatReporter); ok {
		return reporter.NativeFormats()
	}
	return nil
}

// publishRaw publishes only the metadata of a native payload we deliberately did
// not materialise (Office slide, OLE object, ...). Same-OS peers can ask for the
// original data; other platforms simply filter it out on arrival.
func (a *Agent) publishRaw(formats []string) error {
	if len(formats) == 0 {
		return nil
	}
	message := protocol.NewRawUpdate(a.config.GroupID, a.deviceID, formats).WithPlatform(runtime.GOOS, formats)
	if err := a.mq.Publish(protocol.TopicClipboardUpdate, message); err != nil {
		return err
	}
	if err := a.flushMQ(5 * time.Second); err != nil {
		return err
	}
	a.logger.Info("native clipboard payload descriptor published", "formats", len(formats))
	return nil
}

func (a *Agent) publishText(text string) error {
	message := protocol.NewTextUpdate(a.config.GroupID, a.deviceID, text).WithPlatform(runtime.GOOS, a.nativeFormats())
	if err := a.mq.Publish(protocol.TopicClipboardUpdate, message); err != nil {
		return err
	}
	if err := a.flushMQ(5 * time.Second); err != nil {
		return err
	}
	a.logger.Info("clipboard text update published")
	return nil
}

func (a *Agent) publishFiles(paths []string) error {
	files, err := transfer.BuildFileMetadata(paths)
	if err != nil {
		return err
	}
	if len(files) == 0 {
		return fmt.Errorf("selected paths contain no transferable files")
	}
	token, err := a.tokenManager.Issue(files)
	if err != nil {
		return err
	}
	message := protocol.NewFileUpdate(a.config.GroupID, a.deviceID, token, files).WithPlatform(runtime.GOOS, a.nativeFormats())
	if err := a.mq.Publish(protocol.TopicClipboardUpdate, message); err != nil {
		return err
	}
	if err := a.flushMQ(5 * time.Second); err != nil {
		return err
	}
	a.logger.Info("clipboard file metadata published", "token", token, "files", len(files))
	return nil
}

func (a *Agent) publishImage(image []byte, mime string) error {
	if err := transfer.ValidateImagePayload(image); err != nil {
		a.logger.Warn("skip undecodable local image clipboard payload", "mime", mime, "size", len(image), "error", err)
		return nil
	}
	meta, path, err := transfer.StoreImageTemp(a.config.CacheDir, image, mime)
	if err != nil {
		return err
	}
	token, err := a.imageTokens.Issue(meta, path)
	if err != nil {
		return err
	}
	message := protocol.NewImageUpdate(a.config.GroupID, a.deviceID, token, meta).WithPlatform(runtime.GOOS, a.nativeFormats())
	if err := a.mq.Publish(protocol.TopicClipboardUpdate, message); err != nil {
		return err
	}
	if err := a.flushMQ(5 * time.Second); err != nil {
		return err
	}
	a.logger.Info("clipboard image update published", "token", token, "mime", meta.MIME, "size", meta.Size)
	return nil
}

func (a *Agent) onClipboardUpdate(_ string, payload []byte) error {
	message, err := protocol.Decode[protocol.ClipboardUpdateMessage](payload)
	if err != nil {
		return err
	}
	if err := protocol.ValidateClipboardUpdate(message); err != nil {
		return err
	}
	if message.GroupID != a.config.GroupID {
		return nil
	}
	if message.DeviceID == a.deviceID {
		return nil
	}
	if message.OriginalSource == a.deviceID {
		a.logger.Info("ignoring echoed clipboard update from self", "type", message.Type, "token", message.Token, "device", message.DeviceID)
		return nil
	}
	if message.Type != protocol.TypeRaw && !a.config.AutoApply {
		a.cachePending(message)
		return nil
	}
	switch message.Type {
	case protocol.TypeText:
		return a.applyRemoteText(message)
	case protocol.TypeFile:
		return a.applyRemoteFiles(message)
	case protocol.TypeImage:
		return a.applyRemoteImage(message)
	case protocol.TypeRaw:
		return a.applyRemoteRaw(message)
	default:
		return fmt.Errorf("unknown clipboard update type: %s", message.Type)
	}
}

// cachePending stores the newest remote item without touching the local
// clipboard. Applying it later is an explicit user action (hotkey / `agent paste`).
func (a *Agent) cachePending(message protocol.ClipboardUpdateMessage) {
	a.pendingMu.Lock()
	copied := message
	a.pending = &copied
	a.pendingMu.Unlock()
	a.logger.Info("remote clipboard cached (auto_apply disabled); trigger paste to apply",
		"type", message.Type, "from", message.DeviceID, "token", message.Token, "files", len(message.Files))
	clipboard.NotifyPendingItem(describePending(message))
}

// PendingDescription describes the pending item for the `status` command.
func (a *Agent) PendingDescription() string {
	a.pendingMu.Lock()
	defer a.pendingMu.Unlock()
	if a.pending == nil {
		return "no pending remote clipboard item"
	}
	return describePending(*a.pending)
}

func describePending(message protocol.ClipboardUpdateMessage) string {
	switch message.Type {
	case protocol.TypeText:
		return fmt.Sprintf("text from %s (%d chars)", message.DeviceID, len([]rune(message.Text)))
	case protocol.TypeFile:
		names := make([]string, 0, len(message.Files))
		for _, file := range message.Files {
			names = append(names, file.Name)
		}
		return fmt.Sprintf("%d file(s) from %s: %s", len(message.Files), message.DeviceID, strings.Join(names, ", "))
	case protocol.TypeImage:
		if message.Image != nil {
			return fmt.Sprintf("image from %s (%s, %d bytes)", message.DeviceID, message.Image.MIME, message.Image.Size)
		}
		return fmt.Sprintf("image from %s", message.DeviceID)
	case protocol.TypeRaw:
		return fmt.Sprintf("native payload from %s: %s", message.DeviceID, strings.Join(message.NativeFormats, ", "))
	default:
		return fmt.Sprintf("%s from %s", message.Type, message.DeviceID)
	}
}

// ApplyPending writes the pending remote item to the local clipboard. This is
// the on-demand part of the "metadata sync + fetch on paste" model.
func (a *Agent) ApplyPending() error {
	a.pendingMu.Lock()
	message := a.pending
	a.pending = nil
	a.pendingMu.Unlock()
	if message == nil {
		return fmt.Errorf("no pending remote clipboard item")
	}
	var err error
	switch message.Type {
	case protocol.TypeText:
		err = a.applyRemoteText(*message)
	case protocol.TypeFile:
		err = a.applyRemoteFiles(*message)
	case protocol.TypeImage:
		err = a.applyRemoteImage(*message)
	default:
		err = fmt.Errorf("pending item type %s cannot be applied yet", message.Type)
	}
	if err != nil {
		return err
	}
	a.logger.Info("pending remote clipboard applied on demand", "type", message.Type, "from", message.DeviceID)
	return nil
}

// keepLocalContent reports whether the local clipboard holds a rich application
// payload (Office slide, embedded object, ...) that replacing would destroy.
func (a *Agent) keepLocalContent(remoteType string, token string) bool {
	guard, ok := a.clipboard.(clipboard.LocalContentGuard)
	if !ok || !guard.LocalContentProtected() {
		return false
	}
	a.logger.Info("keep local clipboard: rich application payload in use", "skipped_remote_type", remoteType, "token", token)
	return true
}

func (a *Agent) applyRemoteText(message protocol.ClipboardUpdateMessage) error {
	if a.keepLocalContent(protocol.TypeText, message.Token) {
		return nil
	}
	data := clipboard.Data{Type: clipboard.DataTypeText, Text: message.Text}
	originDevice := message.OriginalSource
	if originDevice == "" {
		originDevice = message.DeviceID
	}
	if originDevice != "" {
		data.OriginDevice = originDevice
	}
	data.OriginToken = message.Token
	data.Fingerprint = clipboard.Fingerprint(data)
	a.setSuppressFingerprint(data.Fingerprint)
	if err := a.clipboard.Write(data); err != nil {
		return err
	}
	a.logger.Info("remote text applied to clipboard", "from", originDevice, "token", data.OriginToken, "chars", len(message.Text))
	return nil
}

func (a *Agent) applyRemoteFiles(message protocol.ClipboardUpdateMessage) error {
	if a.keepLocalContent(protocol.TypeFile, message.Token) {
		return nil
	}
	state := cache.RemoteClipboardState{
		Token:        message.Token,
		GroupID:      message.GroupID,
		SourceDevice: message.DeviceID,
		Files:        message.Files,
		CreatedAt:    message.CreatedAt,
		Status:       "pending",
	}
	if err := a.store.SaveRemoteClipboard(state); err != nil {
		return err
	}
	if err := a.store.SaveTransferState(state); err != nil {
		return err
	}
	presentation, err := a.presentRemoteFiles(state)
	if err != nil {
		return err
	}
	if presentation.Handled {
		a.logger.Info("remote file metadata presented by platform", "token", message.Token, "source_device", message.DeviceID, "files", len(message.Files))
		return nil
	}
	data := clipboard.Data{Type: clipboard.DataTypeFiles, Files: presentation.Paths}
	data.Fingerprint = clipboard.Fingerprint(data)
	a.setSuppressFingerprint(data.Fingerprint)
	if err := a.clipboard.Write(data); err != nil {
		return err
	}
	a.logger.Info("remote file metadata cached", "token", message.Token, "source_device", message.DeviceID, "files", len(message.Files))
	return nil
}

// applyRemoteRaw is the receiver-side filter for native payloads the source
// deliberately did not materialise. The source always publishes them; here we
// decide whether this device could ever use them.
func (a *Agent) applyRemoteRaw(message protocol.ClipboardUpdateMessage) error {
	switch {
	case message.OS != "" && message.OS != runtime.GOOS:
		a.logger.Info("skip native payload: source platform differs",
			"source_os", message.OS, "local_os", runtime.GOOS, "formats", len(message.NativeFormats))
	case a.clipboard == nil:
		return nil
	default:
		// Same OS: the payload could be restored faithfully. Content is fetched on
		// demand like files (not implemented yet), so nothing is applied now and
		// the local clipboard stays untouched.
		a.logger.Info("native payload available from same-OS peer; paste-time fetch not implemented yet",
			"formats", len(message.NativeFormats), "sample", sampleFormats(message.NativeFormats))
	}
	return nil
}

func sampleFormats(formats []string) []string {
	if len(formats) > 4 {
		return formats[:4]
	}
	return formats
}

func (a *Agent) applyRemoteImage(message protocol.ClipboardUpdateMessage) error {
	if a.keepLocalContent(protocol.TypeImage, message.Token) {
		return nil
	}
	if message.Image == nil {
		return fmt.Errorf("remote image metadata is missing")
	}
	a.logger.Info("remote image metadata received", "token", message.Token, "source_device", message.DeviceID, "mime", message.Image.MIME)
	return a.requestImageTransfer(message.Token, message.DeviceID)
}

func (a *Agent) onClipboardRequest(_ string, payload []byte) error {
	message, err := protocol.Decode[protocol.ClipboardRequestMessage](payload)
	if err != nil {
		return err
	}
	if err := protocol.ValidateClipboardRequest(message); err != nil {
		return err
	}
	if message.GroupID != a.config.GroupID {
		return nil
	}
	if message.TargetDevice != a.deviceID {
		return nil
	}
	if message.Type == protocol.TypeImage {
		meta, path, ok := a.imageTokens.Lookup(message.Token)
		if !ok {
			a.logger.Warn("ignore image transfer request for expired or unknown token", "token", message.Token, "requester", message.RequesterID)
			a.reportTransferError(message.Token, protocol.TypeImage, message.RequesterID, protocol.TransferErrorTokenExpired, "image transfer token is no longer available; copy the image again on the source device")
			return nil
		}
		a.logger.Info("image transfer request received", "token", message.Token, "requester", message.RequesterID)
		if err := a.imageSender.Send(message.Token, meta, path, message.RequesterID); err != nil {
			a.reportTransferError(message.Token, protocol.TypeImage, message.RequesterID, protocol.TransferErrorSendFailed, err.Error())
			return err
		}
		return a.flushMQ(10 * time.Second)
	}
	files, ok := a.tokenManager.Lookup(message.Token)
	if ok {
		a.logger.Info("file transfer request received", "token", message.Token, "requester", message.RequesterID)
		if err := a.sender.SendFiles(context.Background(), message.Token, files, message.RequesterID); err != nil {
			a.reportTransferError(message.Token, protocol.TypeFile, message.RequesterID, protocol.TransferErrorSendFailed, err.Error())
			return err
		}
		return nil
	}
	a.logger.Warn("ignore file transfer request for expired or unknown token", "token", message.Token, "requester", message.RequesterID)
	a.reportTransferError(message.Token, protocol.TypeFile, message.RequesterID, protocol.TransferErrorTokenExpired, "file transfer token is no longer available; copy the file again on the source device")
	return nil
}

func (a *Agent) onTransferError(_ string, payload []byte) error {
	message, err := protocol.Decode[protocol.TransferErrorMessage](payload)
	if err != nil {
		return err
	}
	if err := protocol.ValidateTransferError(message); err != nil {
		return err
	}
	if message.GroupID != a.config.GroupID {
		return nil
	}
	if message.TargetDevice != a.deviceID || message.SourceDevice == a.deviceID {
		return nil
	}
	a.logger.Warn("remote transfer error received", "token", message.Token, "type", message.Type, "reason", message.Reason, "error", message.Message)
	failure := fmt.Errorf("remote transfer failed (%s): %s", message.Reason, message.Message)
	switch message.Type {
	case protocol.TypeImage:
		_ = a.imageReceiver.FailToken(message.Token, failure)
	default:
		_ = a.receiver.FailToken(message.Token, failure)
	}
	return nil
}

// reportTransferError tells the requesting device why a transfer cannot be
// served, so it can fail fast instead of waiting for a timeout.
func (a *Agent) reportTransferError(token string, dataType string, targetDevice string, reason string, detail string) {
	message := protocol.NewTransferError(a.config.GroupID, token, dataType, a.deviceID, targetDevice, reason, detail)
	if err := a.mq.Publish(protocol.TopicTransferError, message); err != nil {
		a.logger.Error("publish transfer error failed", "token", token, "error", err)
		return
	}
	if err := a.flushMQ(5 * time.Second); err != nil {
		a.logger.Error("flush transfer error failed", "token", token, "error", err)
	}
}

func (a *Agent) clearRequested(token string) {
	a.mu.Lock()
	delete(a.requested, token)
	a.mu.Unlock()
}

func (a *Agent) onFileChunk(_ string, payload []byte) error {
	message, err := protocol.Decode[protocol.FileChunkMessage](payload)
	if err != nil {
		return err
	}
	if err := protocol.ValidateFileChunk(message); err != nil {
		return err
	}
	if message.GroupID != a.config.GroupID {
		return nil
	}
	if message.TargetDevice != a.deviceID || message.SourceDevice == a.deviceID {
		return nil
	}
	if message.Seq == 1 {
		a.logger.Info("remote file chunk received", "token", message.Token, "file", message.FileName, "source_device", message.SourceDevice, "total", message.Total)
	}
	if err := a.store.MarkReceiving(message.Token); err != nil {
		return err
	}
	return a.receiver.HandleChunk(message)
}

func (a *Agent) onFileComplete(_ string, payload []byte) error {
	message, err := protocol.Decode[protocol.FileCompleteMessage](payload)
	if err != nil {
		return err
	}
	if err := protocol.ValidateFileComplete(message); err != nil {
		return err
	}
	if message.GroupID != a.config.GroupID {
		return nil
	}
	if message.TargetDevice != a.deviceID || message.SourceDevice == a.deviceID {
		return nil
	}
	a.logger.Info("remote file complete received", "token", message.Token, "file", message.FileName, "source_device", message.SourceDevice, "total_chunks", message.TotalChunks, "size", message.Size)
	return a.receiver.HandleComplete(message)
}

func (a *Agent) onImageChunk(_ string, payload []byte) error {
	message, err := protocol.Decode[protocol.ImageChunkMessage](payload)
	if err != nil {
		return err
	}
	if err := protocol.ValidateImageChunk(message); err != nil {
		return err
	}
	if message.GroupID != a.config.GroupID {
		return nil
	}
	if message.SourceDevice == a.deviceID {
		return nil
	}
	if message.TargetDevice != a.deviceID {
		return nil
	}
	if message.Seq == 1 {
		a.logger.Info("remote image chunk received", "token", message.Token, "source_device", message.SourceDevice, "total", message.Total)
	}
	return a.imageReceiver.HandleChunk(message)
}

func (a *Agent) onImageComplete(_ string, payload []byte) error {
	message, err := protocol.Decode[protocol.ImageCompleteMessage](payload)
	if err != nil {
		return err
	}
	if err := protocol.ValidateImageComplete(message); err != nil {
		return err
	}
	if message.GroupID != a.config.GroupID {
		return nil
	}
	if message.SourceDevice == a.deviceID {
		return nil
	}
	if message.TargetDevice != a.deviceID {
		return nil
	}
	a.logger.Info("remote image complete received", "token", message.Token, "source_device", message.SourceDevice, "mime", message.Image.MIME, "size", message.Image.Size, "total_chunks", message.TotalChunks)
	return a.imageReceiver.HandleComplete(message)
}

func (a *Agent) RequestRemotePaste(ctx context.Context, timeout time.Duration) error {
	_ = ctx
	current, err := a.clipboard.Read()
	if err != nil {
		return err
	}
	if current.Type != clipboard.DataTypeRemote || current.RemoteMarker == nil {
		return fmt.Errorf("clipboard does not contain remote files")
	}
	marker := current.RemoteMarker
	if marker.GroupID != "" && marker.GroupID != a.config.GroupID {
		return fmt.Errorf("remote clipboard group mismatch: %s", marker.GroupID)
	}
	state := cache.RemoteClipboardState{
		Token:        marker.Token,
		GroupID:      marker.GroupID,
		SourceDevice: marker.SourceDevice,
		Files:        marker.Files,
		CreatedAt:    marker.CreatedAt,
		Status:       "pending",
	}
	if err := a.store.SaveTransferState(state); err != nil {
		return err
	}
	request := protocol.NewRequest(a.config.GroupID, marker.Token, protocol.TypeFile, marker.SourceDevice, a.deviceID)
	if err := a.mq.Publish(protocol.TopicClipboardRequest, request); err != nil {
		return err
	}
	if err := a.mq.Flush(ctx); err != nil {
		return err
	}
	if err := a.store.MarkRequested(marker.Token); err != nil {
		return err
	}
	a.logger.Info("remote paste requested", "token", marker.Token, "source_device", marker.SourceDevice)
	result, err := a.store.WaitForCompletion(marker.Token, timeout)
	if err != nil {
		return err
	}
	var localPaths []string
	for _, file := range result.Files {
		localPath, ok := result.LocalPaths[file.ID]
		if !ok {
			return fmt.Errorf("local file missing for %s", file.Name)
		}
		localPaths = append(localPaths, localPath)
	}
	data := clipboard.Data{Type: clipboard.DataTypeFiles, Files: localPaths}
	data.Fingerprint = clipboard.Fingerprint(data)
	a.setSuppressFingerprint(data.Fingerprint)
	if err := a.clipboard.Write(data); err != nil {
		return err
	}
	a.logger.Info("remote files downloaded and written to clipboard", "token", marker.Token)
	return nil
}

func (a *Agent) EnsureRemoteTransfer(state cache.RemoteClipboardState) error {
	a.mu.Lock()
	if _, ok := a.requested[state.Token]; ok {
		a.mu.Unlock()
		return nil
	}
	a.requested[state.Token] = struct{}{}
	a.mu.Unlock()
	if err := a.receiver.PrepareFiles(state.Token, state.Files); err != nil {
		return err
	}
	if err := a.store.SaveTransferState(state); err != nil {
		return err
	}
	request := protocol.NewRequest(a.config.GroupID, state.Token, protocol.TypeFile, state.SourceDevice, a.deviceID)
	if err := a.mq.Publish(protocol.TopicClipboardRequest, request); err != nil {
		return err
	}
	flushCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := a.mq.Flush(flushCtx); err != nil {
		return err
	}
	if err := a.store.MarkRequested(state.Token); err != nil {
		return err
	}
	a.logger.Info("remote transfer requested", "token", state.Token, "source_device", state.SourceDevice)
	return nil
}

const (
	// A stalled transfer is retried by asking the source device to stream the
	// file again; a dropped chunk (slow consumer on the broker) then shows up as
	// a short retry instead of a user visible paste failure.
	transferStallRetries = 2
	stalledReadTimeout   = 90 * time.Second
)

func (a *Agent) ReadRemoteFile(state cache.RemoteClipboardState, file protocol.FileMeta, offset int64, size int) ([]byte, error) {
	if err := a.EnsureRemoteTransfer(state); err != nil {
		return nil, err
	}
	chunk, err := a.receiver.ReadAt(state.Token, file, offset, size)
	for attempt := 0; attempt < transferStallRetries && isTransferStall(err); attempt++ {
		a.logger.Warn("restarting stalled transfer", "token", state.Token, "file", file.Name, "offset", offset, "attempt", attempt+1, "error", err)
		if resetErr := a.receiver.Reset(state.Token); resetErr != nil {
			a.logger.Warn("reset stalled transfer failed", "token", state.Token, "error", resetErr)
			break
		}
		a.clearRequested(state.Token)
		if ensureErr := a.EnsureRemoteTransfer(state); ensureErr != nil {
			return nil, ensureErr
		}
		chunk, err = a.receiver.ReadAtWithTimeout(state.Token, file, offset, size, stalledReadTimeout)
	}
	if err != nil {
		return nil, err
	}
	return chunk, nil
}

// isTransferStall reports whether the read failed because data never arrived,
// which is the only case worth restarting the transfer for.
func isTransferStall(err error) bool {
	return err != nil && strings.Contains(err.Error(), "timeout waiting for file data")
}

func (a *Agent) requestImageTransfer(token string, sourceDevice string) error {
	a.mu.Lock()
	if _, ok := a.requested[token]; ok {
		a.mu.Unlock()
		return nil
	}
	a.requested[token] = struct{}{}
	a.mu.Unlock()
	request := protocol.NewRequest(a.config.GroupID, token, protocol.TypeImage, sourceDevice, a.deviceID)
	if err := a.mq.Publish(protocol.TopicClipboardRequest, request); err != nil {
		return err
	}
	if err := a.flushMQ(5 * time.Second); err != nil {
		return err
	}
	a.logger.Info("remote image transfer requested", "token", token, "source_device", sourceDevice)
	return nil
}

func (a *Agent) OnFileCompleted(file chunk.CompletedFile) error {
	a.logger.Info("file transfer completed", "token", file.Token, "file_id", file.FileID, "path", file.LocalPath)
	return a.store.MarkFileCompleted(file.Token, file.FileID, file.LocalPath)
}

func (a *Agent) OnTransferError(token string, err error) error {
	a.clearRequested(token)
	a.logger.Error("file transfer failed", "token", token, "error", err)
	return a.store.MarkFailed(token, err)
}

func (a *Agent) OnImageCompleted(image chunk.CompletedImage) error {
	payload, err := os.ReadFile(image.Path)
	if err != nil {
		return fmt.Errorf("read completed image: %w", err)
	}
	data := clipboard.Data{Type: clipboard.DataTypeImage, Image: payload, ImageMIME: image.Meta.MIME}
	data.OriginToken = image.Token
	data.OriginDevice = image.SourceDevice
	data.Fingerprint = clipboard.Fingerprint(data)
	a.setSuppressFingerprintFor(data.Fingerprint, imageSuppressDuration(len(payload)))
	a.logger.Info("writing remote image to clipboard", "token", image.Token, "from", image.SourceDevice, "mime", image.Meta.MIME, "size", len(payload))
	if err := a.clipboard.Write(data); err != nil {
		a.logger.Error("write remote image to clipboard failed", "token", image.Token, "error", err)
		return err
	}
	a.logger.Info("image transfer completed", "token", image.Token, "path", image.Path, "mime", image.Meta.MIME)
	return nil
}

func (a *Agent) OnImageTransferError(token string, err error) error {
	a.clearRequested(token)
	a.logger.Error("image transfer failed", "token", token, "error", err)
	return nil
}

func (a *Agent) setSuppressWindow() {
	a.setSuppressFingerprint("")
	if data, err := a.clipboard.Read(); err == nil {
		a.mu.Lock()
		a.lastSeen = data.Fingerprint
		a.mu.Unlock()
	}
}

func (a *Agent) setSuppressFingerprint(fingerprint string) {
	a.setSuppressFingerprintFor(fingerprint, 1500*time.Millisecond)
}

func (a *Agent) setSuppressFingerprintFor(fingerprint string, duration time.Duration) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.suppressUntil = time.Now().Add(duration)
	if fingerprint != "" {
		a.lastSeen = fingerprint
	}
}

func (a *Agent) flushMQ(timeout time.Duration) error {
	flushCtx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return a.mq.Flush(flushCtx)
}

func imageSuppressDuration(size int) time.Duration {
	if size > 1024*1024 {
		return 10 * time.Second
	}
	return 1500 * time.Millisecond
}

func (a *Agent) presentRemoteFiles(state cache.RemoteClipboardState) (presenter.Presentation, error) {
	if err := a.ensurePresenter(); err != nil {
		if runtime.GOOS == "linux" {
			return presenter.Presentation{}, err
		}
	}
	if a.presenter == nil {
		marker := protocol.RemoteClipboardMarker{
			Token:        state.Token,
			GroupID:      a.config.GroupID,
			SourceDevice: state.SourceDevice,
			Files:        state.Files,
			CreatedAt:    state.CreatedAt,
		}
		encoded, err := protocol.EncodeRemoteMarker(marker)
		if err != nil {
			return presenter.Presentation{}, err
		}
		return presenter.Presentation{Paths: []string{encoded}}, nil
	}
	presentation, err := a.presenter.PresentRemoteFiles(state)
	if err != nil {
		return presenter.Presentation{}, err
	}
	if presentation.Handled || len(presentation.Paths) != 0 {
		return presentation, nil
	}
	marker := protocol.RemoteClipboardMarker{
		Token:        state.Token,
		GroupID:      a.config.GroupID,
		SourceDevice: state.SourceDevice,
		Files:        state.Files,
		CreatedAt:    state.CreatedAt,
	}
	encoded, err := protocol.EncodeRemoteMarker(marker)
	if err != nil {
		return presenter.Presentation{}, err
	}
	return presenter.Presentation{Paths: []string{encoded}}, nil
}

func (a *Agent) ensurePresenter() error {
	if a.presenter != nil {
		return nil
	}
	if runtime.GOOS != "linux" {
		return nil
	}
	a.presenterMu.Lock()
	defer a.presenterMu.Unlock()
	if a.presenter != nil {
		return nil
	}
	recovered, err := presenter.New(a.config.MountDir, a)
	if err != nil {
		return fmt.Errorf("linux remote file presenter is unavailable; auto-recovery failed for mount %s: %w", a.config.MountDir, err)
	}
	a.presenter = recovered
	a.logger.Error("linux remote file presenter recovered", "mount_dir", a.config.MountDir)
	return nil
}
