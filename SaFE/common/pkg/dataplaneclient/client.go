/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

// Package dataplaneclient reads a data plane cluster's dataplane-api through that cluster's
// kube-apiserver service proxy, with the credentials of the rest.Config it is built from.
package dataplaneclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

const (
	// DefaultNamespace and DefaultService locate dataplane-api in a data plane cluster.
	DefaultNamespace = "primus-safe-dataplane"
	DefaultService   = "dataplane-api:http"
	// DefaultTimeout bounds a call whose context has no deadline.
	DefaultTimeout = 30 * time.Second

	// CallerHeader names the calling component; dataplane-api requires it.
	CallerHeader = "X-Dataplane-Caller"
	// APIPrefix is the path of the version this client speaks.
	APIPrefix = "/dataplane/v1"
)

// Callers dataplane-api knows.
const (
	CallerAPIServer       = "safe-apiserver"
	CallerResourceManager = "safe-resource-manager"
	CallerJobManager      = "safe-job-manager"
	CallerDebugAgent      = "debug-agent"
)

// Options configure a Client. Caller is required.
type Options struct {
	Caller string
	// Namespace and Service ("<name>:<port name>") of dataplane-api; the defaults when empty.
	Namespace string
	Service   string
	// Timeout bounds a call, its retry included, when the context has no deadline.
	Timeout time.Duration
}

// Client calls one cluster's dataplane-api. A read that fails in transport or with a 5xx is
// retried once; a 429 or any other 4xx is not.
type Client struct {
	rest rest.Interface
	opts Options
}

// New returns a client sending through rc, a REST client of the cluster's core API group.
func New(rc rest.Interface, opts Options) (*Client, error) {
	if rc == nil {
		return nil, errors.New("dataplaneclient: no REST client")
	}
	if opts.Caller == "" {
		return nil, errors.New("dataplaneclient: Options.Caller is required")
	}
	if opts.Namespace == "" {
		opts.Namespace = DefaultNamespace
	}
	if opts.Service == "" {
		opts.Service = DefaultService
	}
	if opts.Timeout <= 0 {
		opts.Timeout = DefaultTimeout
	}
	return &Client{rest: rc, opts: opts}, nil
}

// NewForConfig returns a client for the cluster cfg reaches.
func NewForConfig(cfg *rest.Config, opts Options) (*Client, error) {
	cs, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("dataplaneclient: %w", err)
	}
	return New(cs.CoreV1().RESTClient(), opts)
}

// Error is an answer of dataplane-api, or of the kube-apiserver in front of it, that is not a
// success. Store names the store that could not answer when dataplane-api says so.
type Error struct {
	StatusCode int
	Code       string
	Message    string
	Store      string
	ServerTime time.Time
	// RetryAfter is the wait a 429 asks for.
	RetryAfter time.Duration
}

func (e *Error) Error() string {
	var b strings.Builder
	fmt.Fprintf(&b, "dataplane-api: HTTP %d", e.StatusCode)
	if e.Code != "" {
		b.WriteString(" " + e.Code)
	}
	if e.Store != "" {
		b.WriteString(" (" + e.Store + ")")
	}
	if e.Message != "" {
		b.WriteString(": " + e.Message)
	}
	return b.String()
}

// IsNotFound tells whether err is a 404.
func IsNotFound(err error) bool { return statusOf(err) == http.StatusNotFound }

// IsRateLimited tells whether err is a 429.
func IsRateLimited(err error) bool { return statusOf(err) == http.StatusTooManyRequests }

// IsUnavailable tells whether the data could not be read: a 5xx, a store that is down, or no
// answer at all. It is false for a request the server refused (4xx) and for a cancelled call.
func IsUnavailable(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) {
		return false
	}
	var e *Error
	if errors.As(err, &e) {
		return e.StatusCode >= 500
	}
	return true
}

func statusOf(err error) int {
	var e *Error
	if errors.As(err, &e) {
		return e.StatusCode
	}
	return 0
}

type errorBody struct {
	Error struct {
		Code    string `json:"code"`
		Message string `json:"message"`
		Store   string `json:"store"`
	} `json:"error"`
	ServerTime time.Time `json:"server_time"`
}

// call sends one request and decodes a success into out.
func (c *Client) call(ctx context.Context, method, path string, query url.Values, body any, out any) error {
	var payload []byte
	if body != nil {
		var err error
		if payload, err = json.Marshal(body); err != nil {
			return fmt.Errorf("dataplaneclient: encode request: %w", err)
		}
	}
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, c.opts.Timeout)
		defer cancel()
	}
	var (
		data []byte
		err  error
	)
	for attempt := 0; attempt < 2; attempt++ {
		var status int
		data, status, err = c.once(ctx, method, path, query, payload)
		if err == nil || ctx.Err() != nil || (status != 0 && status < 500) {
			break
		}
	}
	if err != nil {
		return err
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("dataplaneclient: decode %s %s: %w", method, path, err)
	}
	return nil
}

// once sends the request; status is 0 when no HTTP answer came back.
func (c *Client) once(ctx context.Context, method, path string, query url.Values, payload []byte) ([]byte, int, error) {
	req := c.rest.Verb(method).
		AbsPath("/api/v1/namespaces", c.opts.Namespace, "services", c.opts.Service, "proxy", APIPrefix, path).
		SetHeader(CallerHeader, c.opts.Caller).
		SetHeader("Accept", "application/json").
		MaxRetries(0)
	for k, vs := range query {
		for _, v := range vs {
			req = req.Param(k, v)
		}
	}
	if payload != nil {
		req = req.SetHeader("Content-Type", "application/json").Body(payload)
	}
	res := req.Do(ctx)
	var status int
	res.StatusCode(&status)
	data, err := res.Raw()
	if err == nil {
		return data, status, nil
	}
	if status == 0 {
		var se apierrors.APIStatus
		if errors.As(err, &se) {
			status = int(se.Status().Code)
		}
	}
	if status == 0 {
		return nil, 0, fmt.Errorf("dataplaneclient: %s %s: %w", method, path, err)
	}
	return nil, status, decodeError(status, data, err)
}

// decodeError reads dataplane-api's error body, or else the kube-apiserver's Status.
func decodeError(status int, data []byte, restErr error) error {
	e := &Error{StatusCode: status}
	var body errorBody
	if json.Unmarshal(data, &body) == nil && body.Error.Code != "" {
		e.Code, e.Message, e.Store, e.ServerTime = body.Error.Code, body.Error.Message, body.Error.Store, body.ServerTime
	} else {
		var st struct {
			Message string `json:"message"`
		}
		if json.Unmarshal(data, &st) == nil && st.Message != "" {
			e.Message = st.Message
		} else if len(data) > 0 {
			e.Message = truncate(strings.TrimSpace(string(data)), 300)
		} else if restErr != nil {
			e.Message = restErr.Error()
		}
	}
	if s, ok := apierrors.SuggestsClientDelay(restErr); ok && s > 0 {
		e.RetryAfter = time.Duration(s) * time.Second
	}
	return e
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}
