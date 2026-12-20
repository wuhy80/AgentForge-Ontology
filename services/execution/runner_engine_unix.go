//go:build !windows

package execution

import (
	"context"
	"errors"
	"net"
	"path"
	"strings"
)

func localDockerDialer(host string) (func(context.Context) (net.Conn, error), error) {
	socket, ok := strings.CutPrefix(host, "unix://")
	if !ok || !path.IsAbs(socket) || path.Clean(socket) != socket || socket == "/" || strings.ContainsAny(socket, "?#%\x00\r\n") {
		return nil, errors.New("执行服务只支持本机 Docker Unix 套接字")
	}
	return func(ctx context.Context) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", socket)
	}, nil
}
