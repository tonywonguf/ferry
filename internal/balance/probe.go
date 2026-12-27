package balance

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"

	"github.com/tonywonguf/ferry/internal/config"
)

// Probe checks one backend. A nil error means healthy.
type Probe func(ctx context.Context, b *Backend) error

// NewProbe returns the probe for a health_check value. client sends the http
// and grpc checks, path is the path of the http check.
func NewProbe(kind string, client *http.Client, path string) Probe {
	switch kind {
	case config.CheckGRPC:
		return grpcProbe(client)
	case config.CheckTCP:
		return tcpProbe
	}
	return HTTPProbe(client, path)
}

// HTTPProbe returns a probe that does GET path and accepts 2xx responses.
func HTTPProbe(client *http.Client, path string) Probe {
	return func(ctx context.Context, b *Backend) error {
		u := *b.URL
		u.Path, u.RawQuery = path, ""
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
		if err != nil {
			return err
		}
		resp, err := client.Do(req)
		if err != nil {
			return err
		}
		resp.Body.Close()
		if resp.StatusCode == http.StatusUnsupportedMediaType {
			return fmt.Errorf(`status 415; for a gRPC backend set health_check to "grpc"`)
		}
		if resp.StatusCode < 200 || resp.StatusCode > 299 {
			return fmt.Errorf("status %d", resp.StatusCode)
		}
		return nil
	}
}

// grpcProbe calls grpc.health.v1.Health/Check for the whole server. The request
// is an empty message: one flag byte and four length bytes, all zero. The
// answer has one field, number 1, with the status. 1 means SERVING.
func grpcProbe(client *http.Client) Probe {
	return func(ctx context.Context, b *Backend) error {
		u := *b.URL
		u.Path, u.RawQuery = "/grpc.health.v1.Health/Check", ""
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), bytes.NewReader(make([]byte, 5)))
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", "application/grpc")
		req.Header.Set("TE", "trailers")
		resp, err := client.Do(req)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		msg, err := io.ReadAll(io.LimitReader(resp.Body, 1024))
		if err != nil {
			return err
		}
		if resp.StatusCode != 200 || len(msg) < 7 || msg[0] != 0 || msg[5] != 0x08 {
			return fmt.Errorf("no health status: http status %d, grpc-status %q", resp.StatusCode,
				resp.Header.Get("Grpc-Status")+resp.Trailer.Get("Grpc-Status"))
		}
		if msg[6] != 1 {
			return fmt.Errorf("health status %d, want 1 (SERVING)", msg[6])
		}
		return nil
	}
}

// tcpProbe only opens a connection.
func tcpProbe(ctx context.Context, b *Backend) error {
	var d net.Dialer
	c, err := d.DialContext(ctx, "tcp", hostPort(b.URL))
	if err != nil {
		return err
	}
	return c.Close()
}

func hostPort(u *url.URL) string {
	port := u.Port()
	if port == "" {
		port = u.Scheme // "http" and "https" are also names of ports
	}
	return net.JoinHostPort(u.Hostname(), port)
}
