package execution

import (
	"context"
	"errors"
	"net"
	"strings"

	"github.com/Microsoft/go-winio"
)

func localDockerDialer(host string) (func(context.Context) (net.Conn, error), error) {
	switch host {
	case "npipe:////./pipe/dockerDesktopLinuxEngine", "npipe:////./pipe/docker_engine":
		pipe := strings.ReplaceAll(strings.TrimPrefix(host, "npipe://"), "/", `\`)
		return func(ctx context.Context) (net.Conn, error) { return winio.DialPipeContext(ctx, pipe) }, nil
	default:
		return nil, errors.New("执行服务只支持本机 Docker 命名管道")
	}
}
