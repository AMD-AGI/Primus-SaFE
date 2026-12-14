/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

// Package dataplaneclient reads a data plane cluster's dataplane-api through that cluster's
// kube-apiserver service proxy. It sends with the REST client the management plane already holds
// for the cluster, so the kube-apiserver authenticates the caller and its API Priority and
// Fairness limits it by ServiceAccount. The SaFE apiserver calls dataplane-api, and so does the
// DumpLog OpsJob to search logs.
package dataplaneclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/url"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/rest"
)

const (
	// DefaultNamespace and DefaultService locate dataplane-api in a data plane cluster.
	DefaultNamespace = "primus-safe-dataplane"
	DefaultService   = "dataplane-api:http"
	// DefaultTimeout bounds a call whose context has no deadline.
	DefaultTimeout = 30 * time.Second

	// CallerHeader names the calling component. It is optional and only labels dataplane-api's
	// access log and metrics.
	CallerHeader = "X-Dataplane-Caller"
	// APIPrefix is the path of the version this client speaks.
	APIPrefix = "/dataplane/v1"

	// jsonContentType labels the bodies of the typed calls.
	jsonContentType = "application/json"
)

// Callers dataplane-api labels by name; any other is counted as unknown.
const (
	CallerAPIServer       = "safe-apiserver"
	CallerResourceManager = "safe-resource-manager"
	CallerJobManager      = "safe-job-manager"
	CallerDebugAgent      = "debug-agent"
)

// Options configure a Client.
type Options struct {
	// Caller is sent in CallerHeader when set.
	Caller string
	// Namespace and Service ("<name>:<port name>") of dataplane-api; the defaults when empty.
	Namespace string
	Service   string
	// Timeout bounds a call, its retry included, when the context has no deadline.
	Timeout time.Duration
}

// Client calls one cluster's dataplane-api. A read that gets no answer, or that the kube-apiserver
// cannot deliver to dataplane-api (502, 503 or 504 without dataplane-api's error code), is retried
// once after a short wait; dataplane-api's own errors are not.
type Client struct {
	rest rest.Interface
	opts Options
	// sleep replaces the wait before a retry in tests.
	sleep func(ctx context.Context, d time.Duration) bool
}

// New returns a client sending through rc, the core API group REST client of the cluster's
// client factory, factory.ClientSet().CoreV1().RESTClient(). Calls share its transport,
// credentials and client-side rate limiter; the client builds no HTTP stack of its own.
func New(rc rest.Interface, opts Options) (*Client, error) {
	if rc == nil {
		return nil, errors.New("dataplaneclient: no REST client")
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

// Error is an answer of dataplane-api, or of the kube-apiserver in front of it, that is not a
// success. Store names the store that could not answer when dataplane-api says so.
type Error struct {
	StatusCode int
	Code       string
	Message    string
	Store      string
	ServerTime time.Time
	// RetryAfter is the wait the answer asks for, e.g. a 429's.
	RetryAfter time.Duration
	// Body is the answer's body as it came, for callers that pass dataplane-api's answers on.
	Body []byte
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

// IsTooManyRequests tells whether err is a 429: dataplane-api serving as many requests as it
// takes, or the kube-apiserver's API Priority and Fairness refusing the caller. Neither is retried.
func IsTooManyRequests(err error) bool { return statusOf(err) == http.StatusTooManyRequests }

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
	data, err := c.send(ctx, method, path, query, payload, jsonContentType)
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

// Do sends method to path under APIPrefix with query and body as given, the body labelled
// contentType when it is set, and returns the body of a success as it is. A failure is an *Error
// as for the typed calls, with the answer's body in Body, and a failed attempt is retried the same
// way. A path that is not a ValidPath is refused before anything is sent. It serves callers that
// pass dataplane-api's answers on.
func (c *Client) Do(ctx context.Context, method, path string, query url.Values, body []byte,
	contentType string) ([]byte, error) {
	if !ValidPath(path) {
		return nil, fmt.Errorf("dataplaneclient: invalid path %q", path)
	}
	return c.send(ctx, method, path, query, body, contentType)
}

// ValidPath reports whether path stays under APIPrefix: it starts with "/" and has no empty, "."
// or ".." segment, which the request's path joining would otherwise resolve out of the service
// proxy.
func ValidPath(path string) bool {
	if !strings.HasPrefix(path, "/") {
		return false
	}
	for _, seg := range strings.Split(path[1:], "/") {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
	}
	return true
}

// send sends a request within the call's time, the client's timeout when ctx has no deadline, and
// retries a retriable failure once after a backoff.
func (c *Client) send(ctx context.Context, method, path string, query url.Values, payload []byte,
	contentType string) ([]byte, error) {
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
		if attempt > 0 && !c.backoff(ctx) {
			break
		}
		data, _, err = c.once(ctx, method, path, query, payload, contentType)
		if !retriable(err) || ctx.Err() != nil {
			break
		}
	}
	return data, err
}

// retriable tells whether a failed attempt is retried: no answer at all, or a 502, 503 or 504 that
// carries no error code of dataplane-api, which is the kube-apiserver's proxy failing to reach it.
// dataplane-api's own answers are not: a store that timed out has used most of the call's time and
// would only be asked again while it struggles, one that is not configured stays so, and a 429
// asks the caller to back off.
func retriable(err error) bool {
	if err == nil {
		return false
	}
	var e *Error
	if !errors.As(err, &e) {
		return true
	}
	switch e.StatusCode {
	case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return e.Code == ""
	}
	return false
}

// retryBackoff is the shortest wait before the retry; up to as much again is added at random, so
// the callers of a dataplane-api that just came back do not all retry at once.
const retryBackoff = 100 * time.Millisecond

// backoff waits before a retry, and reports false when the call's time ends first.
func (c *Client) backoff(ctx context.Context) bool {
	wait := retryBackoff + time.Duration(rand.Int64N(int64(retryBackoff)))
	if c.sleep != nil {
		return c.sleep(ctx, wait)
	}
	t := time.NewTimer(wait)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// once sends the request; status is 0 when no HTTP answer came back. client-go's own retries,
// which would follow a 429's Retry-After, are off.
func (c *Client) once(ctx context.Context, method, path string, query url.Values, payload []byte,
	contentType string) ([]byte, int, error) {
	req := c.rest.Verb(method).
		AbsPath("/api/v1/namespaces", c.opts.Namespace, "services", c.opts.Service, "proxy", APIPrefix, path).
		SetHeader("Accept", "application/json").
		MaxRetries(0)
	if c.opts.Caller != "" {
		req = req.SetHeader(CallerHeader, c.opts.Caller)
	}
	for k, vs := range query {
		for _, v := range vs {
			req = req.Param(k, v)
		}
	}
	if payload != nil {
		if contentType != "" {
			req = req.SetHeader("Content-Type", contentType)
		}
		req = req.Body(payload)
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
	e := &Error{StatusCode: status, Body: data}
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
