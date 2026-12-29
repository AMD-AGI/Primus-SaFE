/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resources

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
)

const sshTestPassword = "test-password"

// sshHost is an SSH server on a loopback address. It answers a command with its own name and the
// command, and forwards connections as a jump host does. "hang" runs until it is killed.
type sshHost struct {
	node   *v1.Node
	killed chan struct{}
}

func startSSHHost(t *testing.T, name, ip string, key ssh.PublicKey) *sshHost {
	t.Helper()
	_, private, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	signer, err := ssh.NewSignerFromKey(private)
	require.NoError(t, err)
	cfg := &ssh.ServerConfig{
		PasswordCallback: func(c ssh.ConnMetadata, password []byte) (*ssh.Permissions, error) {
			if c.User() == "ops" && string(password) == sshTestPassword {
				return nil, nil
			}
			return nil, errors.New("refused")
		},
		PublicKeyCallback: func(c ssh.ConnMetadata, offered ssh.PublicKey) (*ssh.Permissions, error) {
			if key != nil && c.User() == opsReadSSHRoot && string(offered.Marshal()) == string(key.Marshal()) {
				return nil, nil
			}
			return nil, errors.New("refused")
		},
	}
	cfg.AddHostKey(signer)
	listener, err := net.Listen("tcp", ip+":0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })
	port := int32(listener.Addr().(*net.TCPAddr).Port)
	host := &sshHost{killed: make(chan struct{}, 1), node: &v1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec:       v1.NodeSpec{PrivateIP: ip, Port: &port, SSHSecret: &corev1.ObjectReference{Name: "password", Namespace: "ns"}},
	}}
	go func() {
		for {
			raw, err := listener.Accept()
			if err != nil {
				return
			}
			go host.serve(raw, cfg)
		}
	}()
	return host
}

func (h *sshHost) serve(raw net.Conn, cfg *ssh.ServerConfig) {
	conn, channels, requests, err := ssh.NewServerConn(raw, cfg)
	if err != nil {
		return
	}
	defer conn.Close()
	go ssh.DiscardRequests(requests)
	for offered := range channels {
		if offered.ChannelType() == "direct-tcpip" {
			go forwardSSH(offered)
			continue
		}
		channel, requests, err := offered.Accept()
		if err != nil {
			return
		}
		go h.session(channel, requests)
	}
}

func (h *sshHost) session(channel ssh.Channel, requests <-chan *ssh.Request) {
	for request := range requests {
		switch request.Type {
		case "exec":
			command := string(request.Payload[4:])
			_ = request.Reply(true, nil)
			if command == "hang" {
				continue
			}
			_, _ = fmt.Fprintf(channel, "%s ran %s", h.node.Name, command)
			status := uint32(0)
			if command == "fails" {
				_, _ = io.WriteString(channel.Stderr(), "no such thing")
				status = 3
			}
			_, _ = channel.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{status}))
			_ = channel.Close()
		case "signal":
			h.killed <- struct{}{}
		}
	}
}

func forwardSSH(offered ssh.NewChannel) {
	var to struct {
		Host       string
		Port       uint32
		Origin     string
		OriginPort uint32
	}
	if ssh.Unmarshal(offered.ExtraData(), &to) != nil {
		return
	}
	conn, err := net.Dial("tcp", net.JoinHostPort(to.Host, fmt.Sprint(to.Port)))
	if err != nil {
		_ = offered.Reject(ssh.ConnectionFailed, "refused")
		return
	}
	channel, requests, err := offered.Accept()
	if err != nil {
		return
	}
	go ssh.DiscardRequests(requests)
	go func() { _, _ = io.Copy(channel, conn); _ = channel.Close() }()
	_, _ = io.Copy(conn, channel)
	_ = conn.Close()
}

func sshSecrets(t *testing.T, objects ...client.Object) client.Client {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	objects = append(objects, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "password", Namespace: "ns"}, Data: map[string][]byte{
		opsReadSSHUserKey: []byte("ops"), opsReadSSHPassKey: []byte(sshTestPassword),
	}})
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
}

// downNode is a node on whose address nothing listens.
func downNode(t *testing.T, name string) *v1.Node {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.9:0")
	require.NoError(t, err)
	port := int32(listener.Addr().(*net.TCPAddr).Port)
	require.NoError(t, listener.Close())
	return &v1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: v1.NodeSpec{
		PrivateIP: "127.0.0.9", Port: &port, SSHSecret: &corev1.ObjectReference{Name: "password", Namespace: "ns"},
	}}
}

func TestRunOpsReadSSH(t *testing.T) {
	master := startSSHHost(t, "master-2", "127.0.0.2", nil)
	worker := startSSHHost(t, "worker-1", "127.0.0.3", nil)
	down := downNode(t, "master-1")
	cli, cluster := sshSecrets(t), &v1.Cluster{}
	masters := []*v1.Node{down, master.node}

	got, err := runOpsReadSSH(t.Context(), cli, masters, nil, cluster, "uptime")
	require.NoError(t, err)
	assert.Equal(t, []any{"master-2", "master-2 ran uptime", 0, false}, []any{got.Target, got.Stdout, got.ExitCode, got.Truncated},
		"the next master runs it when one does not answer")

	got, err = runOpsReadSSH(t.Context(), cli, masters, nil, cluster, "kubectl get nodes")
	require.NoError(t, err)
	assert.Equal(t, "master-2 ran sudo -n kubectl --kubeconfig=/etc/kubernetes/admin.conf get nodes", got.Stdout)

	got, err = runOpsReadSSH(t.Context(), cli, masters, worker.node, cluster, "uptime")
	require.NoError(t, err)
	assert.Equal(t, []string{"worker-1", "worker-1 ran uptime"}, []string{got.Target, got.Stdout}, "through the master that answers")

	got, err = runOpsReadSSH(t.Context(), cli, []*v1.Node{master.node}, master.node.DeepCopy(), cluster, "fails")
	require.NoError(t, err)
	assert.Equal(t, []any{"master-2", 3, "no such thing"}, []any{got.Target, got.ExitCode, got.Stderr}, "a master as the target needs no jump")

	_, err = runOpsReadSSH(t.Context(), cli, masters, down, cluster, "uptime")
	assert.ErrorContains(t, err, "master-1")
	_, err = runOpsReadSSH(t.Context(), cli, []*v1.Node{down}, nil, cluster, "uptime")
	assert.ErrorContains(t, err, "dial control-plane node master-1")
	_, err = runOpsReadSSH(t.Context(), cli, nil, nil, cluster, "uptime")
	assert.Error(t, err)
}

func TestRunOpsReadSSH_EndsAtTheDeadline(t *testing.T) {
	master := startSSHHost(t, "master-1", "127.0.0.2", nil)
	worker := startSSHHost(t, "worker-1", "127.0.0.3", nil)
	silent, err := net.Listen("tcp", "127.0.0.4:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = silent.Close() })
	port := int32(silent.Addr().(*net.TCPAddr).Port)
	mute := master.node.DeepCopy()
	mute.Name, mute.Spec.PrivateIP, mute.Spec.Port = "mute", "127.0.0.4", &port

	for _, c := range []struct {
		name    string
		masters []*v1.Node
		target  *v1.Node
		runsOn  *sshHost
	}{
		{"on a master", []*v1.Node{master.node}, nil, master},
		{"through a master", []*v1.Node{master.node}, worker.node, worker},
		{"a master that never greets", []*v1.Node{mute}, nil, nil},
		{"a node that never greets", []*v1.Node{master.node}, mute, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
			defer cancel()
			start := time.Now()
			_, err := runOpsReadSSH(ctx, sshSecrets(t), c.masters, c.target, &v1.Cluster{}, "hang")
			assert.ErrorIs(t, err, context.DeadlineExceeded)
			assert.Less(t, time.Since(start), 3*time.Second)
			if c.runsOn != nil {
				select {
				case <-c.runsOn.killed:
				case <-time.After(3 * time.Second):
					t.Error("the command was not killed")
				}
			}
		})
	}
}

func TestOpsReadSSHConfig(t *testing.T) {
	public, private, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	key, err := ssh.NewPublicKey(public)
	require.NoError(t, err)
	block, err := ssh.MarshalPrivateKey(private, "")
	require.NoError(t, err)
	secret := func(name string, data map[string][]byte) client.Object {
		return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "ns"}, Data: data}
	}
	cli := sshSecrets(t,
		secret("key", map[string][]byte{opsReadSSHKeyKey: pem.EncodeToMemory(block)}),
		secret("bad-key", map[string][]byte{opsReadSSHKeyKey: []byte("x")}),
		secret("empty", nil),
		secret("wrong", map[string][]byte{opsReadSSHUserKey: []byte("ops"), opsReadSSHPassKey: []byte("wrong")}))
	host := startSSHHost(t, "master-1", "127.0.0.2", key)
	run := func(name string) (string, error) {
		node := host.node.DeepCopy()
		node.Spec.SSHSecret = &corev1.ObjectReference{Name: name, Namespace: "ns"}
		got, err := runOpsReadSSH(t.Context(), cli, []*v1.Node{node}, nil, &v1.Cluster{}, "uptime")
		if err != nil {
			return "", err
		}
		return got.Stdout, nil
	}
	got, err := run("key")
	require.NoError(t, err)
	assert.True(t, strings.HasSuffix(got, "ran uptime"), "a key signs in as root when the secret names no account")
	for _, name := range []string{"bad-key", "empty", "wrong", "missing"} {
		_, err := run(name)
		assert.Error(t, err, name)
	}
}
