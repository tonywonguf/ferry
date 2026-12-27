package main

import (
	"net/http"
	"time"

	"github.com/tonywonguf/ferry/internal/config"
	"github.com/tonywonguf/ferry/internal/tlsconf"
)

// newTransport builds the backend transport of a pool: HTTP/1.1, h2c with
// prior knowledge, or HTTP/2 over TLS.
func newTransport(pc config.Pool) (*http.Transport, error) {
	tr := &http.Transport{
		MaxIdleConnsPerHost:   64,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		DisableCompression:    true, // the encoding is between client and backend
		ResponseHeaderTimeout: 0,    // gRPC streams may stay quiet for long
		HTTP2:                 &http.HTTP2Config{SendPingTimeout: 30 * time.Second},
	}
	var p http.Protocols
	switch pc.Protocol {
	case config.ProtoH2C:
		p.SetUnencryptedHTTP2(true)
	case config.ProtoH2:
		p.SetHTTP2(true)
	default:
		p.SetHTTP1(true)
	}
	tr.Protocols = &p
	tc, err := tlsconf.Client(pc.TLSCAFile, pc.TLSServerName)
	if err != nil {
		return nil, err
	}
	tr.TLSClientConfig = tc
	return tr, nil
}
