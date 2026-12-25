/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package ssh_handlers

import (
	"io"
	"net"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/httpstream"
)

// podStream is a stream of a port-forward connection: the Pod's end of the data stream answers "pod" and the port.
type podStream struct {
	io.Reader
	headers http.Header
}

func (s *podStream) Write(p []byte) (int, error) { return len(p), nil }
func (s *podStream) Close() error                { return nil }
func (s *podStream) Reset() error                { return nil }
func (s *podStream) Headers() http.Header        { return s.headers }
func (s *podStream) Identifier() uint32          { return 0 }

// podPortForward is the port-forward connection to a Pod.
type podPortForward struct {
	closed chan bool
	once   sync.Once
}

func (c *podPortForward) Dial(...string) (httpstream.Connection, string, error) {
	return c, "portforward.k8s.io", nil
}

func (c *podPortForward) CreateStream(headers http.Header) (httpstream.Stream, error) {
	r, w := io.Pipe()
	if headers.Get(corev1.StreamType) == corev1.StreamTypeData {
		go func() { _, _ = io.WriteString(w, "pod:"+headers.Get(corev1.PortHeader)); _ = w.Close() }()
	} else {
		_ = w.Close()
	}
	return &podStream{Reader: r, headers: headers}, nil
}

func (c *podPortForward) Close() error                       { c.once.Do(func() { close(c.closed) }); return nil }
func (c *podPortForward) CloseChan() <-chan bool             { return c.closed }
func (c *podPortForward) SetIdleTimeout(time.Duration)       {}
func (c *podPortForward) RemoveStreams(...httpstream.Stream) {}

// clientChannel is a direct-tcpip channel whose client reads what the server writes.
type clientChannel struct {
	fakeNewChannel
	received *io.PipeWriter
}

func (c *clientChannel) Accept() (ssh.Channel, <-chan *ssh.Request, error) {
	reqs := make(chan *ssh.Request)
	close(reqs)
	return &receivingChannel{received: c.received, done: make(chan struct{})}, reqs, nil
}

type receivingChannel struct {
	fakeChannel
	received *io.PipeWriter
	done     chan struct{}
	once     sync.Once
}

func (c *receivingChannel) Read([]byte) (int, error)    { <-c.done; return 0, io.EOF }
func (c *receivingChannel) Write(p []byte) (int, error) { return c.received.Write(p) }
func (c *receivingChannel) Close() error {
	c.once.Do(func() { close(c.done); _ = c.received.Close() })
	return nil
}

// A forwarded connection reaches the port of the Pod. The originator the client states is information about the
// client's end and is no address to connect to.
func TestDirectForwardReachesThePodOnly(t *testing.T) {
	other, err := net.Listen("tcp", "127.0.0.2:0")
	require.NoError(t, err)
	defer other.Close()
	go func() {
		for {
			conn, err := other.Accept()
			if err != nil {
				return
			}
			_, _ = io.WriteString(conn, "another host")
			_ = conn.Close()
		}
	}()
	port := uint32(other.Addr().(*net.TCPAddr).Port)
	for name, origin := range map[string]forwardChannelData{
		"another host":     {OriginAddr: "127.0.0.2", OriginPort: port},
		"the client's end": {OriginAddr: "192.0.2.7", OriginPort: 51234},
		"none":             {},
		"an invalid port":  {OriginAddr: "127.0.0.1", OriginPort: 1 << 20},
	} {
		t.Run(name, func(t *testing.T) {
			origin.DestAddr, origin.DestPort = "localhost", 8080
			r, w := io.Pipe()
			channel := &clientChannel{received: w}
			pod := &podPortForward{closed: make(chan bool)}
			require.NoError(t, (&SshHandler{}).forward(t.Context(), pod, origin, channel))
			got := make(chan string, 1)
			go func() { data, _ := io.ReadAll(r); got <- string(data) }()
			select {
			case data := <-got:
				require.Equal(t, "pod:8080", data)
			case <-time.After(5 * time.Second):
				t.Fatal("nothing was forwarded")
			}
			select {
			case <-pod.closed:
			case <-time.After(5 * time.Second):
				t.Fatal("the connection to the Pod is left open")
			}
		})
	}
}
