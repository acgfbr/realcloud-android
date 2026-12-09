package main

import (
	"context"
	"errors"
	"io"
	"sync"
	"time"
)

// Files over the REST API (no WebRTC): the platform sends and requests the file in pieces over the
// same websocket as the commands (up to 4 MB each; Go encodes []byte as base64 in JSON). Each
// transfer has a platform id; pieces arrive in order (the platform waits for the
// reply to one before sending the next). With no piece for 2 min, the transfer is cancelled.
//
// Upload:  file_put {xfer, seq, data, name?, mime?, size?, last}  seq 0 opens; last closes and returns the FileInfo
// Download: file_get {xfer, collection, id, offset}               offset 0 opens; returns data, eof (and the FileInfo on the 1st)

const (
	xferChunkMax = 4 << 20
	xferIdle     = 2 * time.Minute
	xferMaxOpen  = 8
)

var (
	errXfer     = errors.New("transferência desconhecida ou expirada")
	errXferBad  = errors.New("pedaço de arquivo inválido")
	errXferMany = errors.New("transferências demais ao mesmo tempo")
)

type putXfer struct {
	serial, session string
	pw              *io.PipeWriter
	seq             int
	done            chan struct{}
	info            any // FileInfo (file) or ApkResult (APK)
	err             error
	timer           *time.Timer
	cancel          context.CancelFunc
}

type getXfer struct {
	serial, session string
	info            FileInfo
	rc              io.ReadCloser
	offset          int64
	timer           *time.Timer
	cancel          context.CancelFunc
}

type fileXfers struct {
	mu   sync.Mutex
	puts map[string]*putXfer
	gets map[string]*getXfer
}

func (x *fileXfers) count() int { return len(x.puts) + len(x.gets) }

// put receives a piece of a file upload (goes to the profile's gallery/Downloads).
func (x *fileXfers) put(reg *Registry, m platformCmd) (any, error) {
	return x.putTo(m, func(ctx context.Context, r io.Reader) (any, error) {
		return reg.UploadFile(ctx, m.Serial, m.Session, m.Name, m.Mime, m.Size, r)
	})
}

// putApk receives a piece of the renter's APK; on the last one, installs it in the profile (apkinstall.go).
// deny (platform list) comes in the first piece.
func (x *fileXfers) putApk(reg *Registry, m platformCmd) (any, error) {
	return x.putTo(m, func(ctx context.Context, r io.Reader) (any, error) {
		return reg.InstallSessionAPK(ctx, m.Serial, m.Session, r, m.Deny)
	})
}

// putTo: a chunked upload; consume reads the bytes as they arrive and returns the result at the end.
func (x *fileXfers) putTo(m platformCmd, consume func(ctx context.Context, r io.Reader) (any, error)) (any, error) {
	if m.Xfer == "" || len(m.Data) > xferChunkMax {
		return nil, errXferBad
	}
	x.mu.Lock()
	if x.puts == nil {
		x.puts = map[string]*putXfer{}
	}
	p := x.puts[m.Xfer]
	if m.Seq == 0 && p == nil {
		if x.count() >= xferMaxOpen {
			x.mu.Unlock()
			return nil, errXferMany
		}
		pr, pw := io.Pipe()
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
		p = &putXfer{serial: m.Serial, session: m.Session, pw: pw, done: make(chan struct{}), cancel: cancel}
		id := m.Xfer
		p.timer = time.AfterFunc(xferIdle, func() { x.dropPut(id, errXfer) })
		x.puts[id] = p
		go func() {
			defer close(p.done)
			p.info, p.err = consume(ctx, pr)
			pr.CloseWithError(errors.Join(p.err, io.ErrClosedPipe)) // whoever is still writing gets an error
		}()
	}
	x.mu.Unlock()
	if p == nil || p.serial != m.Serial || p.session != m.Session || p.seq != m.Seq {
		return nil, errXfer
	}
	p.timer.Reset(xferIdle)
	p.seq++
	if len(m.Data) > 0 {
		if _, err := p.pw.Write(m.Data); err != nil {
			<-p.done
			x.dropPut(m.Xfer, nil)
			if p.err != nil {
				return nil, p.err
			}
			return nil, err
		}
	}
	if !m.Last {
		return map[string]int{"received": p.seq}, nil
	}
	p.timer.Stop() // the end may take a while (installing the APK): don't cancel for idleness
	p.pw.Close()
	<-p.done
	x.dropPut(m.Xfer, nil)
	if p.err != nil {
		return nil, p.err
	}
	return p.info, nil
}

func (x *fileXfers) dropPut(id string, err error) {
	x.mu.Lock()
	p := x.puts[id]
	delete(x.puts, id)
	x.mu.Unlock()
	if p == nil {
		return
	}
	p.timer.Stop()
	if err != nil {
		p.pw.CloseWithError(err)
	}
	p.cancel()
}

// get returns the next piece of the download.
func (x *fileXfers) get(reg *Registry, m platformCmd) (any, error) {
	if m.Xfer == "" {
		return nil, errXferBad
	}
	x.mu.Lock()
	if x.gets == nil {
		x.gets = map[string]*getXfer{}
	}
	g := x.gets[m.Xfer]
	if m.Offset == 0 && g == nil {
		if x.count() >= xferMaxOpen {
			x.mu.Unlock()
			return nil, errXferMany
		}
		x.mu.Unlock()
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
		info, rc, err := reg.OpenFile(ctx, m.Serial, m.Session, m.Coll, m.FileID)
		if err != nil {
			cancel()
			return nil, err
		}
		id := m.Xfer
		g = &getXfer{serial: m.Serial, session: m.Session, info: info, rc: rc, cancel: cancel}
		g.timer = time.AfterFunc(xferIdle, func() { x.dropGet(id) })
		x.mu.Lock()
		x.gets[id] = g
	}
	x.mu.Unlock()
	if g == nil || g.serial != m.Serial || g.session != m.Session || g.offset != m.Offset {
		return nil, errXfer
	}
	g.timer.Reset(xferIdle)
	buf := make([]byte, xferChunkMax)
	n, err := io.ReadFull(g.rc, buf)
	eof := errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)
	if err != nil && !eof {
		x.dropGet(m.Xfer)
		return nil, err
	}
	g.offset += int64(n)
	out := map[string]any{"data": buf[:n], "eof": eof}
	if m.Offset == 0 {
		out["file"] = g.info
	}
	if eof {
		x.dropGet(m.Xfer)
	}
	return out, nil
}

func (x *fileXfers) dropGet(id string) {
	x.mu.Lock()
	g := x.gets[id]
	delete(x.gets, id)
	x.mu.Unlock()
	if g == nil {
		return
	}
	g.timer.Stop()
	g.rc.Close()
	g.cancel()
}
