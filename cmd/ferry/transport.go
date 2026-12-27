package main

import (
	"crypto/sha256"
	"fmt"
	"net"
	"net/http"
	"os"
	"time"

	"github.com/tonywonguf/ferry/internal/config"
	"github.com/tonywonguf/ferry/internal/tlsconf"
)

// transportKey names all settings of newTransport, with the contents of the CA
// file. A pool with the same key keeps its connections over a reload.
func transportKey(pc config.Pool) (string, error) {
	var ca []byte
	if pc.TLSCAFile != "" {
		var err error
		if ca, err = os.ReadFile(pc.TLSCAFile); err != nil {
			return "", err
		}
	}
	return fmt.Sprint(pc.Protocol, pc.ConnectTimeout, pc.ResponseTimeout, pc.TLSServerName, sha256.Sum256(ca)), nil
}

// newTransport builds the backend transport of a pool: HTTP/1.1, h2c with
// prior knowledge, or HTTP/2 over TLS.
func newTransport(pc config.Pool) (*http.Transport, error) {
	tr := &http.Transport{
		DialContext:           (&net.Dialer{Timeout: time.Duration(pc.ConnectTimeout)}).DialContext,
		MaxIdleConnsPerHost:   64,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		DisableCompression:    true, // the encoding is between client and backend
		ResponseHeaderTimeout: time.Duration(pc.ResponseTimeout),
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
