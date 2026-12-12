package control

import (
	"context"
	"fmt"
	"io"
	"net"
	"sync"
)

// SockProxy relays raw bytes between stdin/stdout and the Control API Unix socket.
// Invoked as "ci-gate _sock-proxy" via ContainerExec (UID 65532:65532).
func SockProxy(ctx context.Context, sockPath string, in io.Reader, out io.Writer) error {
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", sockPath)
	if err != nil {
		return fmt.Errorf("dial unix %s: %w", sockPath, err)
	}
	defer conn.Close()

	go func() {
		<-ctx.Done()
		_ = conn.Close()
	}()

	var wg sync.WaitGroup
	wg.Add(2)

	var copyErr error
	var errOnce sync.Once
	recordErr := func(e error) {
		if e != nil {
			errOnce.Do(func() { copyErr = e })
		}
	}

	go func() {
		defer wg.Done()
		if _, err := io.Copy(conn, in); err != nil {
			recordErr(err)
		}
		if uc, ok := conn.(*net.UnixConn); ok {
			_ = uc.CloseWrite()
		}
	}()

	go func() {
		defer wg.Done()
		if _, err := io.Copy(out, conn); err != nil {
			recordErr(err)
		}
	}()

	wg.Wait()
	return copyErr
}
