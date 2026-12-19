package socialtest

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	spb "google.golang.org/genproto/googleapis/rpc/status"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/proto"
)

// Client calls ktbuf unary RPCs over HTTP: POST {BaseURL}/api/{package}.{Service}/{Method} with a
// raw protobuf body (Content-Type application/proto). Success is a 2xx with grpc-status 0 (or no
// header); anything else is an *Error built from grpc-status, the HTTP status and the text body.
type Client struct {
	BaseURL string
	HTTP    *http.Client
	// Header is added to every call (e.g. Authorization).
	Header http.Header
}

// NewClient targets a base URL such as httptest.Server.URL.
func NewClient(baseURL string) *Client { return &Client{BaseURL: strings.TrimRight(baseURL, "/")} }

// Error is a failed call.
type Error struct {
	Code       codes.Code
	HTTPStatus int
	Message    string
	// Details is the decoded grpc-status-details-bin google.rpc.Status, if present and valid.
	Details *spb.Status
}

func (e *Error) Error() string {
	return fmt.Sprintf("rpc error: code = %s (http %d) desc = %s", e.Code, e.HTTPStatus, e.Message)
}

// CodeOf returns the grpc code of err (OK for nil, Unknown for non-RPC errors).
func CodeOf(err error) codes.Code {
	if err == nil {
		return codes.OK
	}
	if e, ok := err.(*Error); ok {
		return e.Code
	}
	return codes.Unknown
}

// Call invokes fullMethod ("pkg.v1.Service/Method", optionally with a leading slash).
func (c *Client) Call(ctx context.Context, fullMethod string, req, resp proto.Message) error {
	var body []byte
	if req != nil {
		var err error
		if body, err = proto.Marshal(req); err != nil {
			return err
		}
	}
	out, err := c.CallRaw(ctx, fullMethod, body)
	if err != nil {
		return err
	}
	if resp == nil {
		return nil
	}
	return proto.Unmarshal(out, resp)
}

// CallRaw posts already-encoded protobuf bytes and returns the raw response bytes.
func (c *Client) CallRaw(ctx context.Context, fullMethod string, body []byte) ([]byte, error) {
	method := strings.TrimPrefix(fullMethod, "/")
	svc, name, ok := strings.Cut(method, "/")
	if !ok || svc == "" || name == "" {
		return nil, fmt.Errorf("socialtest: method %q is not pkg.Service/Method", fullMethod)
	}
	target := c.BaseURL + "/api/" + url.PathEscape(svc) + "/" + url.PathEscape(name)
	hreq, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	for k, vs := range c.Header {
		for _, v := range vs {
			hreq.Header.Add(k, v)
		}
	}
	hreq.Header.Set("Content-Type", "application/proto")
	hc := c.HTTP
	if hc == nil {
		hc = http.DefaultClient
	}
	hresp, err := hc.Do(hreq)
	if err != nil {
		return nil, err
	}
	defer hresp.Body.Close()
	payload, err := io.ReadAll(hresp.Body)
	if err != nil {
		return nil, err
	}
	code, hasHeader := codes.OK, false
	if h := hresp.Header.Get("grpc-status"); h != "" {
		n, perr := strconv.Atoi(h)
		if perr != nil || n < 0 || n > int(codes.Unauthenticated) {
			return nil, &Error{Code: codes.DataLoss, HTTPStatus: hresp.StatusCode, Message: "malformed grpc-status " + strconv.Quote(h)}
		}
		code, hasHeader = codes.Code(n), true
	}
	if !hasHeader && hresp.StatusCode/100 != 2 {
		code = codeFromHTTP(hresp.StatusCode)
	}
	if code == codes.OK && hresp.StatusCode/100 == 2 {
		return payload, nil
	}
	e := &Error{Code: code, HTTPStatus: hresp.StatusCode, Message: string(payload)}
	if d := hresp.Header.Get("grpc-status-details-bin"); d != "" {
		if raw, derr := base64.RawStdEncoding.DecodeString(strings.TrimRight(d, "=")); derr == nil {
			st := &spb.Status{}
			if proto.Unmarshal(raw, st) == nil && codes.Code(st.Code) == code {
				e.Details = st
			}
		}
	}
	return nil, e
}

func codeFromHTTP(status int) codes.Code {
	switch status {
	case 400:
		return codes.InvalidArgument
	case 401:
		return codes.Unauthenticated
	case 403:
		return codes.PermissionDenied
	case 404:
		return codes.NotFound
	case 409:
		return codes.Aborted
	case 429:
		return codes.ResourceExhausted
	case 501:
		return codes.Unimplemented
	case 503:
		return codes.Unavailable
	case 504:
		return codes.DeadlineExceeded
	}
	return codes.Unknown
}
