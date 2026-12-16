package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// Session files (P0.3): the renter sends a photo, video or document to the work profile
// and downloads what is in it. Everything goes through the profile's own MediaStore (`content --user N`): the
// file shows up in the apps' gallery (Instagram, TikTok...) and goes away with the profile at the end of the
// session. The bytes go straight to the host app inside the profile over a local socket, in blocks of
// 16 MB in the agent's memory (filesock.go); `content write/read` is kept as a fallback for an
// old app. Nothing is written to the host's storage or to /data/local/tmp.
//
// Only works with a work profile: without one (debug mode, old device) the user would be
// 0, the host's, and that is never allowed.

const (
	fileMaxBytes = 500 << 20 // 500 MB per file (a video to post fits with room to spare)
	fileListMax  = 200
	fileFolder   = "Real Cloud"
)

var (
	ErrNoProfile = errors.New("arquivos só funcionam numa sessão com perfil de trabalho")
	mimeRe       = regexp.MustCompile(`^[a-z]+/[a-z0-9.+-]{1,80}$`)
)

// FileInfo is a file in the session's profile.
type FileInfo struct {
	ID         int64  `json:"id"`
	Collection string `json:"collection"` // images, video, downloads
	Name       string `json:"name"`
	Path       string `json:"path"` // relative folder (DCIM/Real Cloud/)
	Size       int64  `json:"size"`
	Mime       string `json:"mime"`
	Modified   int64  `json:"modified"` // unix ms
}

// MediaStore collections the renter can see (the same ones apps use to pick media)
var fileCollections = map[string]string{
	"images":    "content://media/external/images/media",
	"video":     "content://media/external/video/media",
	"downloads": "content://media/external/downloads",
}

// sessionProfile returns the work profile of the open session (never user 0).
func (r *Registry) sessionProfile(serial, sessionID string) (int, error) {
	user := 0
	var err error
	if !r.with(serial, func(d *Device) {
		switch {
		case d.Session == nil || d.Session.ID != sessionID || sessionID == "":
			err = ErrNoSession
		default:
			user = d.profileUser
		}
	}) {
		return 0, ErrNotFound
	}
	if err != nil {
		return 0, err
	}
	if user <= 0 {
		return 0, ErrNoProfile
	}
	return user, nil
}

// destination: images and videos go to DCIM (they show up in the gallery and in the apps' picker);
// the rest, Download.
func fileDest(mime string) (collection, folder string) {
	switch {
	case strings.HasPrefix(mime, "image/"):
		return "images", "DCIM/" + fileFolder + "/"
	case strings.HasPrefix(mime, "video/"):
		return "video", "DCIM/" + fileFolder + "/"
	}
	return "downloads", "Download/" + fileFolder + "/"
}

// safeName keeps only letters, digits, space and . _ - ( ): the name goes to the phone's shell.
func safeName(name string) string {
	name = name[strings.LastIndexAny(name, `/\`)+1:]
	var b strings.Builder
	for _, c := range name {
		if unicode.IsLetter(c) || unicode.IsDigit(c) || strings.ContainsRune(" ._-(),", c) {
			b.WriteRune(c)
		}
	}
	out := strings.TrimLeft(strings.TrimSpace(b.String()), ".")
	if len([]rune(out)) > 100 {
		out = string([]rune(out)[:100])
	}
	if out == "" {
		out = "arquivo"
	}
	return out
}

func shq(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// UploadFile writes the file to the session's profile. size is the announced size (-1 if unknown).
func (r *Registry) UploadFile(ctx context.Context, serial, sessionID, name, mime string, size int64, body io.Reader) (FileInfo, error) {
	user, err := r.sessionProfile(serial, sessionID)
	if err != nil {
		return FileInfo{}, err
	}
	if size > fileMaxBytes {
		return FileInfo{}, fmt.Errorf("arquivo grande demais (máximo %d MB)", fileMaxBytes>>20)
	}
	mime = strings.ToLower(strings.TrimSpace(strings.Split(mime, ";")[0]))
	if !mimeRe.MatchString(mime) {
		mime = "application/octet-stream"
	}
	name = safeName(name)
	coll, folder := fileDest(mime)
	uri := fileCollections[coll]
	t0 := time.Now()

	// fast path: socket with the profile's app, in blocks (filesock.go)
	f, n, pending, err := r.uploadSock(ctx, serial, user, coll, name, mime, folder, io.LimitReader(body, fileMaxBytes+1))
	switch {
	case err == nil:
		if size >= 0 && n != size {
			r.deleteFile(serial, user, uri, f.ID)
			return FileInfo{}, fmt.Errorf("envio incompleto: chegaram %d de %d bytes", n, size)
		}
		f.Mime, f.Modified = mime, time.Now().UnixMilli()
		log.Printf("%s: arquivo de %d KB no perfil em %.1fs (socket)", serial, n>>10, time.Since(t0).Seconds())
		r.store.Audit("file_upload", serial, map[string]any{"session": sessionID, "collection": coll, "mime": mime, "bytes": n})
		return f, nil
	case errors.Is(err, errOldHostApp):
		body = io.MultiReader(bytes.NewReader(pending), body) // old app: goes through `content`
	default:
		if f.ID != 0 {
			r.deleteFile(serial, user, uri, f.ID)
		}
		return FileInfo{}, fmt.Errorf("gravar no perfil: %w", err)
	}

	f = FileInfo{}
	if err := r.hostJSON(ctx, serial, user, "FILE_NEW", fmt.Sprintf("--es coll %s --es name %s --es mime %s --es folder %s",
		coll, shq(name), shq(mime), shq(folder)), &f); err != nil {
		return FileInfo{}, fmt.Errorf("criar o arquivo no perfil: %w", err)
	}
	tNew := time.Since(t0)
	target := fmt.Sprintf("%s/%d", uri, f.ID)
	fail := func(err error) (FileInfo, error) {
		r.deleteFile(serial, user, uri, f.ID)
		return FileInfo{}, err
	}

	// adb shell -T (no pseudo-terminal: binary passes through intact) instead of exec-in: exec-in
	// discards the command's output, and `content` reports errors only as text (exits with 0 anyway)
	cmd := noWindow(exec.CommandContext(ctx, r.adb.Bin, "-s", serial, "shell", "-T", "content", "write", "--user", strconv.Itoa(user), "--uri", target))
	counter := &countingReader{r: io.LimitReader(body, fileMaxBytes+1)}
	cmd.Stdin = counter
	out, err := cmd.CombinedOutput()
	if err == nil && providerError(out) {
		err = errors.New("o MediaProvider do perfil recusou")
	}
	if err != nil {
		return fail(fmt.Errorf("gravar no perfil: %v: %s", err, firstLines(out, 2)))
	}
	if counter.n > fileMaxBytes {
		return fail(fmt.Errorf("arquivo grande demais (máximo %d MB)", fileMaxBytes>>20))
	}
	if size >= 0 && counter.n != size {
		return fail(fmt.Errorf("envio incompleto: chegaram %d de %d bytes", counter.n, size))
	}
	f.Size, f.Mime, f.Collection, f.Modified = counter.n, mime, coll, time.Now().UnixMilli()
	log.Printf("%s: arquivo de %d KB no perfil em %.1fs (content: criar %.1fs, gravar %.1fs)", serial, counter.n>>10,
		time.Since(t0).Seconds(), tNew.Seconds(), (time.Since(t0) - tNew).Seconds())
	r.store.Audit("file_upload", serial, map[string]any{"session": sessionID, "collection": coll, "mime": mime, "bytes": counter.n})
	return f, nil
}

// deleteFile deletes from the profile the file of a failed upload (error path: may be slow).
func (r *Registry) deleteFile(serial string, user int, uri string, id int64) {
	if id > 0 {
		r.adb.Shell(context.Background(), serial, fmt.Sprintf("content delete --user %d --uri %s/%d", user, uri, id), 20*time.Second)
	}
}

type countingReader struct {
	r io.Reader
	n int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

// ListFiles: photos, videos and downloads in the profile, most recent first.
func (r *Registry) ListFiles(ctx context.Context, serial, sessionID string) ([]FileInfo, error) {
	user, err := r.sessionProfile(serial, sessionID)
	if err != nil {
		return nil, err
	}
	var all []FileInfo
	if err := r.hostJSON(ctx, serial, user, "FILES_LIST", "", &all); err != nil {
		return nil, fmt.Errorf("listar os arquivos do perfil: %w", err)
	}
	// most recent first, merging the collections
	for i := 1; i < len(all); i++ {
		for j := i; j > 0 && all[j].Modified > all[j-1].Modified; j-- {
			all[j], all[j-1] = all[j-1], all[j]
		}
	}
	if len(all) > fileListMax {
		all = all[:fileListMax]
	}
	return all, nil
}

// OpenFile opens a file in the profile for reading (Close waits for adb to finish).
func (r *Registry) OpenFile(ctx context.Context, serial, sessionID, coll string, id int64) (FileInfo, io.ReadCloser, error) {
	user, err := r.sessionProfile(serial, sessionID)
	if err != nil {
		return FileInfo{}, nil, err
	}
	uri, ok := fileCollections[coll]
	if !ok || id <= 0 {
		return FileInfo{}, nil, ErrNotFound
	}
	var f FileInfo
	if err := r.hostJSON(ctx, serial, user, "FILE_INFO", fmt.Sprintf("--es coll %s --el id %d", coll, id), &f); err != nil {
		if strings.Contains(err.Error(), "missing") {
			return FileInfo{}, nil, ErrNotFound
		}
		return FileInfo{}, nil, err
	}
	if f.Collection == "" {
		f.Collection = coll
	}
	// fast path: 16 MB chunks over the app's socket (the 1st one right here, to fall back to `content`
	// if the app is old and so that the error comes out before sending any byte)
	if f.Size > 0 {
		cr := &chunkReader{ctx: ctx, reg: r, serial: serial, user: user, f: f}
		err := cr.fill()
		if err == nil {
			r.store.Audit("file_download", serial, map[string]any{"session": sessionID, "collection": coll, "mime": f.Mime, "bytes": f.Size})
			return f, cr, nil
		}
		if !errors.Is(err, errOldHostApp) {
			return FileInfo{}, nil, fmt.Errorf("ler do perfil: %w", err)
		}
	}
	cmd := noWindow(exec.CommandContext(ctx, r.adb.Bin, "-s", serial, "exec-out", "content", "read", "--user", strconv.Itoa(user), "--uri", fmt.Sprintf("%s/%d", uri, id)))
	out, err := cmd.StdoutPipe()
	if err != nil {
		return FileInfo{}, nil, err
	}
	if err := cmd.Start(); err != nil {
		return FileInfo{}, nil, err
	}
	cr := &cmdReader{r: bufio.NewReaderSize(out, 64<<10), out: out, cmd: cmd}
	// `content read` writes the error to the same output as the bytes: check before sending anything
	if head, _ := cr.r.Peek(len(providerErrPrefix)); providerError(head) {
		rest, _ := io.ReadAll(io.LimitReader(cr.r, 4096))
		cr.Close()
		return FileInfo{}, nil, fmt.Errorf("ler do perfil: %s", firstLines(append(head, rest...), 2))
	}
	r.store.Audit("file_download", serial, map[string]any{"session": sessionID, "collection": coll, "mime": f.Mime, "bytes": f.Size})
	return f, cr, nil
}

type cmdReader struct {
	r   *bufio.Reader
	out io.ReadCloser
	cmd *exec.Cmd
}

func (c *cmdReader) Read(p []byte) (int, error) { return c.r.Read(p) }

func (c *cmdReader) Close() error {
	c.out.Close()
	return c.cmd.Wait()
}

// the `content` command reports errors only as text, always starting like this
const providerErrPrefix = "Error while accessing provider"

func providerError(out []byte) bool {
	return strings.HasPrefix(strings.TrimSpace(string(out)), providerErrPrefix)
}

func firstLines(out []byte, n int) string {
	lines := strings.SplitN(strings.TrimSpace(string(out)), "\n", n+1)
	if len(lines) > n {
		lines = lines[:n]
	}
	return strings.Join(lines, " · ")
}

// hostJSON calls the host app inside the profile; the response is "ok <JSON in base64>".
func (r *Registry) hostJSON(ctx context.Context, serial string, user int, action, extras string, v any) error {
	out, err := r.hostCmdUser(ctx, serial, user, action, extras)
	if err != nil {
		return err
	}
	return parseHostJSON(out, v)
}

// parseHostJSON reads the "ok <JSON in base64>" response from the profile's app.
func parseHostJSON(out string, v any) error {
	out = strings.TrimSuffix(strings.TrimSuffix(strings.TrimSpace(out), " not-owner"), " owner")
	if !strings.HasPrefix(out, "ok ") {
		return fmt.Errorf("app do perfil: %s", out)
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(out, "ok "))
	if err != nil {
		return fmt.Errorf("app do perfil: resposta inválida: %w", err)
	}
	return json.Unmarshal(raw, v)
}

// pruneMediaRecovery deletes from the MediaProvider the recovery data of profiles that no longer
// exist. The MediaProvider writes 4 attributes (xattr) per user on /data/media/0 and, outside
// demo mode, never deletes them when the user is removed. With a new profile per session,
// that directory's attribute space fills up after ~25 profiles (setxattr: E2BIG) and, from
// then on, no new profile can save a photo or video (neither the apps nor the file upload).
// The MediaProvider's own remove_recovery_data method clears the users that no longer exist
// (requires WRITE_MEDIA_STORAGE, which the adb shell has). See docs/host-privacidade/README.md.
func (r *Registry) pruneMediaRecovery(ctx context.Context, serial string) {
	out, err := r.adb.Shell(ctx, serial, "content call --uri content://media --method remove_recovery_data 2>&1", 20*time.Second)
	if strings.Contains(out, "Unsupported call") { // `content` exits with 0 even so
		log.Printf("%s: módulo de mídia do Android antigo, não limpa dados de perfis apagados: atualize o sistema do Google Play no celular, senão os perfis param de salvar arquivos", serial)
	} else if err != nil {
		log.Printf("%s: limpar dados de recuperação do MediaProvider: %v", serial, err)
	}
}

// clipOutMax: what goes from the phone to the browser in one control channel message.
const clipOutMax = 32 << 10

// keycodeCopy: Android's KEYCODE_COPY (copies the selection of the focused app)
const keycodeCopy = 278

// CopyText brings the session profile's clipboard to the renter (phone → computer).
// Since Android 10 only the focused app reads the clipboard (not even the adb shell, with the session's
// own-password profile): the host app opens ClipActivity, transparent, on the virtual display; it
// reads on gaining focus and closes. Only the profile: the phone owner's (user 0) is never read.
func (r *Registry) CopyText(ctx context.Context, st *Stream, serial, sessionID string, pressCopy bool) (string, error) {
	user, err := r.sessionProfile(serial, sessionID)
	if err != nil {
		return "", err
	}
	display, ok := st.SessionScreen()
	if !ok {
		return "", errors.New("a tela da sessão ainda não abriu")
	}
	if pressCopy {
		if err := st.Press(keycodeCopy); err != nil {
			return "", err
		}
		time.Sleep(250 * time.Millisecond) // the app writes the selection to the clipboard
	}
	r.hostCmdUser(ctx, serial, user, "CLIP_GET", "") // discards a stale read
	if _, err := r.adb.Shell(ctx, serial, fmt.Sprintf("am start -W --user %d --display %d -n %s/.ClipActivity", user, display, splashPkg), 15*time.Second); err != nil {
		return "", fmt.Errorf("abrir a leitura da área de transferência: %w", err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		out, err := r.hostCmdUser(ctx, serial, user, "CLIP_GET", "")
		if err != nil {
			return "", err
		}
		out = strings.TrimSuffix(strings.TrimSuffix(strings.TrimSpace(out), " not-owner"), " owner")
		if strings.HasPrefix(out, "ok ") {
			raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(out, "ok "))
			if err != nil {
				return "", err
			}
			t := string(raw)
			if len(t) > clipOutMax {
				t = strings.ToValidUTF8(t[:clipOutMax], "") // cuts without breaking a character at the end
			}
			return t, nil
		}
		if time.Now().After(deadline) {
			return "", errors.New("o celular não entregou a área de transferência")
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// PasteText pastes the renter's text wherever the focus is on the phone. With a work profile, the
// host app (which runs inside the profile) writes the profile's clipboard and the Paste key
// does the rest; without a profile (debug mode), it goes through scrcpy, which writes user 0's.
func (r *Registry) PasteText(ctx context.Context, st *Stream, serial, sessionID, text string) error {
	if len(text) > clipMax {
		return fmt.Errorf("texto grande demais para colar (máximo %d KB)", clipMax>>10)
	}
	user, err := r.sessionProfile(serial, sessionID)
	if errors.Is(err, ErrNoProfile) {
		return st.Paste(text)
	}
	if err != nil {
		return err
	}
	extras := "--es b64 " + base64.StdEncoding.EncodeToString([]byte(text))
	out, err := r.hostCmdUser(ctx, serial, user, "CLIP_SET", extras)
	if err == nil && strings.HasPrefix(out, "timeout") {
		// app's main thread busy (e.g. it just opened a screen): try again once
		out, err = r.hostCmdUser(ctx, serial, user, "CLIP_SET", extras)
	}
	if err != nil {
		return err
	}
	if !strings.HasPrefix(out, "ok") {
		return fmt.Errorf("área de transferência do perfil: %s", out)
	}
	const keyPaste = 279 // KEYCODE_PASTE
	return st.Press(keyPaste)
}
