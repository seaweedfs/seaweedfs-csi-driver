package mountmanager

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"time"
)

// idleConnTimeout bounds the connections that a dropped client leaves
// behind: the mount service keeps idle connections open.
var idleConnTimeout = 90 * time.Second

// takeoverRequestTimeout bounds a takeover request. The mount service waits
// up to takeoverTimeout (5 min) for the new weed mount to take the mount
// over, and the running one first flushes its dirty data, so the client
// waits a little longer.
var takeoverRequestTimeout = 6 * time.Minute

// unmountRequestTimeout bounds an unmount request. The mount service stops
// the weed mount process of the mount, and a successor of it first, and each
// stop can take weedStopTimeout and the time to collect the process after it
// was killed.
func unmountRequestTimeout() time.Duration {
	return 2 * (weedStopTimeout + weedOutputWaitDelay + 2*time.Second)
}

// ErrTakeoverUnsupported is returned by Takeover when the mount service
// predates the request: it answers 404, and an older service would unmount
// the live target if it were asked to mount it.
var ErrTakeoverUnsupported = errors.New("the mount service does not support takeovers")

// Client talks to the mount service over a Unix domain socket.
type Client struct {
	httpClient *http.Client
	// unmountClient and takeoverClient share the transport of httpClient and
	// have the longer timeouts of an unmount and a takeover.
	unmountClient  *http.Client
	takeoverClient *http.Client
	baseURL        string
}

// statusError is a request that the mount service answered with a status of
// 400 or more.
type statusError struct {
	status int
	err    error
}

func (e *statusError) Error() string { return e.err.Error() }
func (e *statusError) Unwrap() error { return e.err }

// NewClient builds a new Client for the given endpoint.
func NewClient(endpoint string) (*Client, error) {
	scheme, address, err := ParseEndpoint(endpoint)
	if err != nil {
		return nil, err
	}
	if scheme != "unix" {
		return nil, fmt.Errorf("unsupported endpoint scheme: %s", scheme)
	}

	dialer := &net.Dialer{}
	transport := &http.Transport{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			return dialer.DialContext(ctx, "unix", address)
		},
		IdleConnTimeout: idleConnTimeout,
	}

	return &Client{
		httpClient: &http.Client{
			Timeout:   30 * time.Second,
			Transport: transport,
		},
		unmountClient: &http.Client{
			Timeout:   unmountRequestTimeout(),
			Transport: transport,
		},
		takeoverClient: &http.Client{
			Timeout:   takeoverRequestTimeout,
			Transport: transport,
		},
		baseURL: "http://unix",
	}, nil
}

// CloseIdleConnections closes the connections that the client keeps open
// between requests, for a client that is dropped after a request.
func (c *Client) CloseIdleConnections() {
	c.httpClient.CloseIdleConnections()
}

// Mount mounts a volume using the mount service.
func (c *Client) Mount(req *MountRequest) (*MountResponse, error) {
	var resp MountResponse
	if err := c.doPost("/mount", req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// Takeover asks the mount service to take over a live mount of a volume at
// the target from the weed mount process that serves it. It returns
// ErrTakeoverUnsupported if the mount service does not know the request.
func (c *Client) Takeover(req *MountRequest) (*MountResponse, error) {
	var resp MountResponse
	if err := c.post(c.takeoverClient, "/takeover", req, &resp); err != nil {
		var statusErr *statusError
		if errors.As(err, &statusErr) && statusErr.status == http.StatusNotFound {
			return nil, ErrTakeoverUnsupported
		}
		return nil, err
	}
	return &resp, nil
}

// SupportsTakeover reports whether the mount service knows the takeover
// request. A service that knows it also leaves the mount of an exited weed
// mount process alone when another one serves it, which the service of the
// running weed must do for a takeover: an older one unmounts the mount right
// after its weed has handed it over. The probe is an empty request, which such
// a service refuses as invalid and an older one answers with 404.
func (c *Client) SupportsTakeover() (bool, error) {
	err := c.doPost("/takeover", &MountRequest{}, &MountResponse{})
	if err == nil {
		return true, nil
	}
	var statusErr *statusError
	if errors.As(err, &statusErr) {
		return statusErr.status != http.StatusNotFound, nil
	}
	return false, err
}

// List returns the mounts the mount service holds. A service that predates
// the request answers 404, which List returns as an error like any other.
func (c *Client) List() ([]ListedMount, error) {
	var resp ListResponse
	if err := c.doPost("/list", &ListRequest{}, &resp); err != nil {
		return nil, err
	}
	return resp.Mounts, nil
}

// Unmount unmounts a volume using the mount service.
func (c *Client) Unmount(req *UnmountRequest) (*UnmountResponse, error) {
	var resp UnmountResponse
	if err := c.post(c.unmountClient, "/unmount", req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// Mounted asks the mount service whether it holds a mount of a volume at a
// target. A mount service that predates the request answers with an error.
func (c *Client) Mounted(req *MountedRequest) (*MountedResponse, error) {
	var resp MountedResponse
	if err := c.doPost("/mounted", req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// Ping reports whether a mount service answers at the endpoint.
func (c *Client) Ping() error {
	resp, err := c.httpClient.Get(c.baseURL + "/healthz")
	if err != nil {
		return fmt.Errorf("call mount service: %w", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.Body.Close()
}

func (c *Client) doPost(path string, payload any, out any) error {
	return c.post(c.httpClient, path, payload, out)
}

func (c *Client) post(httpClient *http.Client, path string, payload any, out any) error {
	body := &bytes.Buffer{}
	if err := json.NewEncoder(body).Encode(payload); err != nil {
		return fmt.Errorf("encode request: %w", err)
	}

	req, err := http.NewRequest(http.MethodPost, c.baseURL+path, body)
	if err != nil {
		return fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("call mount service: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		var errResp ErrorResponse
		if err := json.NewDecoder(resp.Body).Decode(&errResp); err == nil && errResp.Error != "" {
			return &statusError{status: resp.StatusCode, err: errors.New(errResp.Error)}
		}
		data, readErr := io.ReadAll(resp.Body)
		if readErr != nil {
			return &statusError{status: resp.StatusCode, err: fmt.Errorf("mount service error: %s (failed to read body: %v)", resp.Status, readErr)}
		}
		return &statusError{status: resp.StatusCode, err: fmt.Errorf("mount service error: %s (%s)", resp.Status, string(data))}
	}

	if out == nil {
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil
	}

	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return fmt.Errorf("decode response: %w", err)
	}
	return nil
}
