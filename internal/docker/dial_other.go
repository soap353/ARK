//go:build !windows

package docker

import (
	"context"
	"fmt"
	"net"
)

func dialNamedPipe(_ context.Context, pipePath string) (net.Conn, error) {
	return nil, fmt.Errorf("named pipes are only supported on Windows (pipe %q)", pipePath)
}
