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

// Session file bytes go directly to/from the host app in the profile (FileSocket.java), without the
// shell's `content write/read`: just starting `content` takes ~3 s per file on the A06 (measured on
// 07/12/2026: small photo in 4.1 s, of which 3.5 s were the `content write`).
//
// Same scheme as Chrome's remote debugging: the app opens a local socket (abstract namespace)
// with a random name and only accepts the adb shell; the agent reaches it via `adb forward`. It goes in
// chunks of up to 16 MB: the broadcast that keeps the app awake can't exceed 60 s, and the file arrives
// at the renter's internet speed. The chunk stays only in the agent's memory (nothing on disk).

const (
	sockChunk       = 16 << 20
	sockReadyWait   = 10 * time.Second
	sockCmdTimeout  = 60 * time.Second
	sockProbePeriod = 120 * time.Millisecond
)

// errOldHostApp: the profile's app predates FileSocket (answers "unknown"); use `content`.
var errOldHostApp = errors.New("app do perfil sem envio por socket")

func sockName() string {
	b := make([]byte, 12)
	rand.Read(b)
	return "rcfile_" + hex.EncodeToString(b)
}

// sockXfer fires the command in the profile's app and hands the ready connection (the app already sent 'R')
// to use; returns the app's reply, which only arrives after use finishes.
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

	// the socket only exists after the broadcast reaches the app: retry until it answers 'R'
	var conn net.Conn
	deadline := time.Now().Add(sockReadyWait)
	for conn == nil {
		select {
		case x := <-done: // the app answered without opening the socket: error or old app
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
			// waits as long as there is time: with nobody on the other side adb closes the connection by
			// itself, and giving up on one the app already accepted loses the transfer (the app serves one
			// connection; the A25 took more than 2 s to answer on 16/12/2026: "ok 367" with nobody reading)
			c.SetReadDeadline(deadline)
			b := make([]byte, 1)
			if _, err := io.ReadFull(c, b); err == nil && b[0] == 'R' {
				c.SetReadDeadline(time.Time{})
				conn = c
				break
			}
			c.Close() // adb accepts the connection even with nobody on the other side and closes it right after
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

// putChunk sends a chunk; id 0 creates the file. Returns the file as it is after the chunk.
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
		return c.(*net.TCPConn).CloseWrite() // end of chunk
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

// uploadSock writes the file to the profile in chunks over the app's socket. With an old app
// (errOldHostApp, on the 1st chunk) it returns the chunk already read, so the upload continues via `content`.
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

// chunkReader reads the profile's file in pieces of up to 16 MB over the app's socket.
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

// fill fetches the next piece of the file.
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
