package svcgw

import (
	"errors"
	"io"
	"net"
	"os"
	"sync/atomic"
	"time"
)

type closeWriter interface{ CloseWrite() error }

// Splice copies a→b and b→a until both directions have ended. When one side's
// input ends cleanly it half-closes the other side's output (TCP FIN, or a TLS
// close_notify) and keeps the opposite direction running, so request/response
// protocols that shut down their sending side keep working.
//
// A connection on which neither direction has moved a byte for idle is
// aborted (idle <= 0 disables the timeout). An error in either direction
// closes both connections. Splice does not close a or b on a clean finish;
// the caller does. It returns the bytes copied in each direction and the
// first error.
func Splice(a, b net.Conn, idle time.Duration) (aToB, bToA int64, err error) {
	var last atomic.Int64
	last.Store(time.Now().UnixNano())
	type result struct {
		n   int64
		err error
		toB bool
	}
	ch := make(chan result, 2)
	go func() { n, err := pipe(b, a, idle, &last); ch <- result{n: n, err: err, toB: true} }()
	go func() { n, err := pipe(a, b, idle, &last); ch <- result{n: n, err: err} }()
	for range 2 {
		r := <-ch
		if r.toB {
			aToB = r.n
		} else {
			bToA = r.n
		}
		if r.err != nil && err == nil {
			err = r.err
			// Unblock the other direction.
			_ = a.Close()
			_ = b.Close()
		}
	}
	return aToB, bToA, err
}

func pipe(dst, src net.Conn, idle time.Duration, last *atomic.Int64) (int64, error) {
	buf := make([]byte, 32*1024)
	var n int64
	for {
		if idle > 0 {
			_ = src.SetReadDeadline(time.Now().Add(idle))
		}
		nr, rerr := src.Read(buf)
		if nr > 0 {
			last.Store(time.Now().UnixNano())
			if idle > 0 {
				_ = dst.SetWriteDeadline(time.Now().Add(idle))
			}
			nw, werr := dst.Write(buf[:nr])
			n += int64(nw)
			if werr != nil {
				return n, werr
			}
		}
		if rerr == nil {
			continue
		}
		if errors.Is(rerr, os.ErrDeadlineExceeded) &&
			time.Since(time.Unix(0, last.Load())) < idle {
			// The other direction is active; this one is just quiet.
			continue
		}
		if errors.Is(rerr, io.EOF) {
			if cw, ok := dst.(closeWriter); ok {
				_ = cw.CloseWrite()
			}
			return n, nil
		}
		return n, rerr
	}
}
