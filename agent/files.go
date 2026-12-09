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

// Arquivos da sessão (P0.3): quem aluga manda foto, vídeo ou documento para o perfil de trabalho
// e baixa o que está nele. Tudo pela MediaStore do próprio perfil (`content --user N`): o
// arquivo aparece na galeria dos apps (Instagram, TikTok...) e some com o perfil no fim da
// sessão. Os bytes vão direto ao app do host dentro do perfil por socket local, em blocos de
// 16 MB na memória do agente (filesock.go); o `content write/read` fica de reserva para app
// antigo. Nada é gravado no armazenamento do host nem em /data/local/tmp.
//
// Só funciona com perfil de trabalho: sem ele (modo depuração, aparelho antigo) o usuário seria
// o 0, o do host, e isso nunca é permitido.

const (
	fileMaxBytes = 500 << 20 // 500 MB por arquivo (vídeo para postar cabe com folga)
	fileListMax  = 200
	fileFolder   = "Real Cloud"
)

var (
	ErrNoProfile = errors.New("arquivos só funcionam numa sessão com perfil de trabalho")
	mimeRe       = regexp.MustCompile(`^[a-z]+/[a-z0-9.+-]{1,80}$`)
)

// FileInfo é um arquivo do perfil da sessão.
type FileInfo struct {
	ID         int64  `json:"id"`
	Collection string `json:"collection"` // images, video, downloads
	Name       string `json:"name"`
	Path       string `json:"path"` // pasta relativa (DCIM/Real Cloud/)
	Size       int64  `json:"size"`
	Mime       string `json:"mime"`
	Modified   int64  `json:"modified"` // unix ms
}

// coleções da MediaStore que quem aluga pode ver (as mesmas que os apps usam para escolher mídia)
var fileCollections = map[string]string{
	"images":    "content://media/external/images/media",
	"video":     "content://media/external/video/media",
	"downloads": "content://media/external/downloads",
}

// sessionProfile devolve o perfil de trabalho da sessão aberta (nunca o usuário 0).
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

// destino: imagem e vídeo vão para DCIM (aparecem na galeria e no seletor dos apps); o resto, Download.
func fileDest(mime string) (collection, folder string) {
	switch {
	case strings.HasPrefix(mime, "image/"):
		return "images", "DCIM/" + fileFolder + "/"
	case strings.HasPrefix(mime, "video/"):
		return "video", "DCIM/" + fileFolder + "/"
	}
	return "downloads", "Download/" + fileFolder + "/"
}

// safeName deixa só letras, números, espaço e . _ - ( ): o nome vai para o shell do celular.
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

// UploadFile grava o arquivo no perfil da sessão. size é o tamanho anunciado (-1 se desconhecido).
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

	// caminho rápido: socket com o app do perfil, em blocos (filesock.go)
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
		body = io.MultiReader(bytes.NewReader(pending), body) // app antigo: segue pelo `content`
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

	// adb shell -T (sem pseudo-terminal: binário passa intacto) em vez de exec-in: o exec-in
	// descarta a saída do comando, e o `content` avisa erro só por texto (sai com 0 mesmo assim)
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

// deleteFile apaga do perfil o arquivo de um envio que falhou (caminho de erro: pode ser lento).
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

// ListFiles: fotos, vídeos e downloads do perfil, mais recentes primeiro.
func (r *Registry) ListFiles(ctx context.Context, serial, sessionID string) ([]FileInfo, error) {
	user, err := r.sessionProfile(serial, sessionID)
	if err != nil {
		return nil, err
	}
	var all []FileInfo
	if err := r.hostJSON(ctx, serial, user, "FILES_LIST", "", &all); err != nil {
		return nil, fmt.Errorf("listar os arquivos do perfil: %w", err)
	}
	// mais recentes primeiro, juntando as coleções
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

// OpenFile abre um arquivo do perfil para leitura (Close espera o adb terminar).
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
	// caminho rápido: trechos de 16 MB pelo socket do app (o 1º já aqui, para cair no `content`
	// se o app for antigo e para o erro sair antes de mandar qualquer byte)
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
	// o `content read` escreve o erro na mesma saída dos bytes: confere antes de mandar qualquer coisa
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

// o comando `content` avisa erro só por texto, começando sempre assim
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

// hostJSON chama o app do host dentro do perfil; a resposta é "ok <JSON em base64>".
func (r *Registry) hostJSON(ctx context.Context, serial string, user int, action, extras string, v any) error {
	out, err := r.hostCmdUser(ctx, serial, user, action, extras)
	if err != nil {
		return err
	}
	return parseHostJSON(out, v)
}

// parseHostJSON lê a resposta "ok <JSON em base64>" do app do perfil.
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

// pruneMediaRecovery apaga do MediaProvider os dados de recuperação dos perfis que já não
// existem. O MediaProvider grava 4 atributos (xattr) por usuário em /data/media/0 e, fora do
// modo demonstração, nunca os apaga quando o usuário é removido. Com um perfil novo por sessão,
// o espaço de atributos desse diretório lota depois de ~25 perfis (setxattr: E2BIG) e, a partir
// daí, nenhum perfil novo consegue salvar foto ou vídeo (nem os apps, nem o envio de arquivos).
// O método remove_recovery_data do próprio MediaProvider limpa os usuários que não existem mais
// (exige WRITE_MEDIA_STORAGE, que o shell do adb tem). Ver docs/host-privacidade/README.md.
func (r *Registry) pruneMediaRecovery(ctx context.Context, serial string) {
	if _, err := r.adb.Shell(ctx, serial, "content call --uri content://media --method remove_recovery_data", 20*time.Second); err != nil {
		log.Printf("%s: limpar dados de recuperação do MediaProvider: %v", serial, err)
	}
}

// clipOutMax: o que vai do celular para o navegador numa mensagem do canal de controle.
const clipOutMax = 32 << 10

// keycodeCopy: KEYCODE_COPY do Android (copia a seleção do app em foco)
const keycodeCopy = 278

// CopyText traz a área de transferência do perfil da sessão para quem aluga (celular → computador).
// Desde o Android 10 só o app em foco lê a área de transferência (nem o shell do adb, com o perfil
// de senha própria da sessão): o app do host abre a ClipActivity, transparente, na tela virtual; ela
// lê ao ganhar o foco e fecha. Só o perfil: a do dono do celular (usuário 0) nunca é lida.
func (r *Registry) CopyText(ctx context.Context, st *Stream, serial, sessionID string, pressCopy bool) (string, error) {
	user, err := r.sessionProfile(serial, sessionID)
	if err != nil {
		return "", err
	}
	virtual, display := st.Display()
	if !virtual || display == 0 {
		return "", errors.New("a tela da sessão ainda não abriu")
	}
	if pressCopy {
		if err := st.Press(keycodeCopy); err != nil {
			return "", err
		}
		time.Sleep(250 * time.Millisecond) // o app grava a seleção na área de transferência
	}
	r.hostCmdUser(ctx, serial, user, "CLIP_GET", "") // descarta leitura velha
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
				t = strings.ToValidUTF8(t[:clipOutMax], "") // corta sem quebrar caractere no fim
			}
			return t, nil
		}
		if time.Now().After(deadline) {
			return "", errors.New("o celular não entregou a área de transferência")
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// PasteText cola o texto de quem aluga onde estiver o foco no celular. Com perfil de trabalho, o
// app do host (que roda dentro do perfil) grava a área de transferência do perfil e a tecla
// Colar faz o resto; sem perfil (modo depuração), vai pelo scrcpy, que grava a do usuário 0.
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
		// thread principal do app ocupada (ex.: acabou de abrir uma tela): tenta de novo uma vez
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
