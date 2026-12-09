package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"time"
)

// Bytes dos arquivos da sessão direto com o app do host no perfil (FileSocket.java), sem o
// `content write/read` do shell: só subir o `content` leva ~3 s por arquivo no A06 (medido em
// 07/12/2026: foto pequena em 4,1 s, dos quais 3,5 s eram o `content write`).
//
// Mesmo esquema da depuração remota do Chrome: o app abre um socket local (namespace abstrato)
// com nome aleatório e só aceita o shell do adb; o agente chega por `adb forward`. Vai em blocos
// de até 16 MB: o broadcast que segura o app acordado não pode passar de 60 s, e o arquivo vem
// na velocidade da internet de quem aluga. O bloco fica só na memória do agente (nada em disco).

const (
	sockChunk       = 16 << 20
	sockReadyWait   = 10 * time.Second
	sockCmdTimeout  = 60 * time.Second
	sockProbePeriod = 120 * time.Millisecond
)

// errOldHostApp: o app do perfil é anterior ao FileSocket (responde "unknown"); usa o `content`.
var errOldHostApp = errors.New("app do perfil sem envio por socket")

func sockName() string {
	b := make([]byte, 12)
	rand.Read(b)
	return "rcfile_" + hex.EncodeToString(b)
}

// sockXfer dispara o comando no app do perfil e entrega a conexão pronta (o app já mandou 'R')
// a use; devolve a resposta do app, que só chega depois que use terminar.
func (r *Registry) sockXfer(ctx context.Context, serial string, user int, action, extras string, use func(net.Conn) error) (string, error) {
	name := sockName()
	type res struct {
		out string
		err error
	}
	done := make(chan res, 1)
	go func() {
		out, err := r.hostCmdUserT(ctx, serial, user, action, extras+" --es sock "+name, sockCmdTimeout)
		done <- res{out, err}
	}()

	fwd, err := r.adb.Run(ctx, serial, 10*time.Second, "forward", "tcp:0", "localabstract:"+name)
	if err != nil {
		return "", fmt.Errorf("adb forward: %v", err)
	}
	port := strings.TrimSpace(string(fwd))
	defer r.adb.Run(context.Background(), serial, 10*time.Second, "forward", "--remove", "tcp:"+port)

	// o socket só existe depois que o broadcast chega ao app: tenta até ele responder 'R'
	var conn net.Conn
	deadline := time.Now().Add(sockReadyWait)
	for conn == nil {
		select {
		case x := <-done: // o app respondeu sem abrir o socket: erro ou app antigo
			if x.err == nil && strings.HasPrefix(x.out, "unknown") {
				return "", errOldHostApp
			}
			if x.err != nil {
				return "", x.err
			}
			return "", fmt.Errorf("app do perfil: %s", x.out)
		default:
		}
		if time.Now().After(deadline) {
			return "", errors.New("app do perfil não abriu o socket a tempo")
		}
		c, err := net.DialTimeout("tcp", "127.0.0.1:"+port, 2*time.Second)
		if err == nil {
			c.SetReadDeadline(time.Now().Add(2 * time.Second))
			b := make([]byte, 1)
			if _, err := io.ReadFull(c, b); err == nil && b[0] == 'R' {
				c.SetReadDeadline(time.Time{})
				conn = c
				break
			}
			c.Close() // o adb aceita a conexão mesmo sem ninguém do outro lado e fecha em seguida
		}
		time.Sleep(sockProbePeriod)
	}

	useErr := use(conn)
	conn.Close()
	var x res
	select {
	case x = <-done:
	case <-ctx.Done():
		return "", ctx.Err()
	}
	if useErr != nil {
		return "", useErr
	}
	if x.err != nil {
		return "", x.err
	}
	return x.out, nil
}

// putChunk manda um bloco; id 0 cria o arquivo. Devolve o arquivo como está depois do bloco.
func (r *Registry) putChunk(ctx context.Context, serial string, user int, f FileInfo, name, mime, folder string, chunk []byte, last bool) (FileInfo, error) {
	extras := fmt.Sprintf("--es coll %s", f.Collection)
	if f.ID == 0 {
		extras += fmt.Sprintf(" --es name %s --es mime %s --es folder %s", shq(name), shq(mime), shq(folder))
	} else {
		extras += fmt.Sprintf(" --el id %d", f.ID)
	}
	if last {
		extras += " --ez last true"
	}
	out, err := r.sockXfer(ctx, serial, user, "FILE_PUT", extras, func(c net.Conn) error {
		c.SetWriteDeadline(time.Now().Add(sockCmdTimeout))
		if _, err := c.Write(chunk); err != nil {
			return err
		}
		return c.(*net.TCPConn).CloseWrite() // fim do bloco
	})
	if err != nil {
		return f, err
	}
	var got FileInfo
	if err := parseHostJSON(out, &got); err != nil {
		return f, err
	}
	return got, nil
}

// uploadSock grava o arquivo no perfil em blocos pelo socket do app. Com app antigo
// (errOldHostApp, no 1º bloco) devolve o bloco já lido, para o envio seguir pelo `content`.
func (r *Registry) uploadSock(ctx context.Context, serial string, user int, coll, name, mime, folder string, body io.Reader) (FileInfo, int64, []byte, error) {
	f := FileInfo{Collection: coll}
	buf := make([]byte, sockChunk)
	var total int64
	for {
		n, err := io.ReadFull(body, buf)
		last := errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)
		if err != nil && !last {
			return f, total, nil, err
		}
		total += int64(n)
		if total > fileMaxBytes {
			return f, total, nil, fmt.Errorf("arquivo grande demais (máximo %d MB)", fileMaxBytes>>20)
		}
		first := f.ID == 0
		f, err = r.putChunk(ctx, serial, user, f, name, mime, folder, buf[:n], last)
		if errors.Is(err, errOldHostApp) && first {
			return f, total, buf[:n], err
		}
		if err != nil {
			return f, total, nil, err
		}
		if last {
			return f, total, nil, nil
		}
	}
}

// chunkReader lê o arquivo do perfil em trechos de até 16 MB pelo socket do app.
type chunkReader struct {
	ctx    context.Context
	reg    *Registry
	serial string
	user   int
	f      FileInfo
	off    int64
	buf    []byte
	pos    int
}

func (c *chunkReader) Read(p []byte) (int, error) {
	if c.pos >= len(c.buf) {
		if c.off >= c.f.Size {
			return 0, io.EOF
		}
		if err := c.fill(); err != nil {
			return 0, err
		}
	}
	n := copy(p, c.buf[c.pos:])
	c.pos += n
	return n, nil
}

// fill busca o próximo trecho do arquivo.
func (c *chunkReader) fill() error {
	{
		want := min(int64(sockChunk), c.f.Size-c.off)
		var got []byte
		_, err := c.reg.sockXfer(c.ctx, c.serial, c.user, "FILE_GET",
			fmt.Sprintf("--es coll %s --el id %d --el offset %d --el len %d", c.f.Collection, c.f.ID, c.off, want),
			func(conn net.Conn) error {
				conn.SetReadDeadline(time.Now().Add(sockCmdTimeout))
				b, err := io.ReadAll(io.LimitReader(conn, want))
				got = b
				return err
			})
		if err != nil {
			return err
		}
		if len(got) == 0 {
			return io.ErrUnexpectedEOF
		}
		c.buf, c.pos = got, 0
		c.off += int64(len(got))
	}
	return nil
}

func (c *chunkReader) Close() error { c.buf = nil; return nil }
