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

// Client talks to the mount service over a Unix domain socket.
type Client struct {
	httpClient *http.Client
	baseURL    string
}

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

// Unmount unmounts a volume using the mount service.
func (c *Client) Unmount(req *UnmountRequest) (*UnmountResponse, error) {
	var resp UnmountResponse
	if err := c.doPost("/unmount", req, &resp); err != nil {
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
	body := &bytes.Buffer{}
	if err := json.NewEncoder(body).Encode(payload); err != nil {
		return fmt.Errorf("encode request: %w", err)
	}

	req, err := http.NewRequest(http.MethodPost, c.baseURL+path, body)
	if err != nil {
		return fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("call mount service: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		var errResp ErrorResponse
		if err := json.NewDecoder(resp.Body).Decode(&errResp); err == nil && errResp.Error != "" {
			return errors.New(errResp.Error)
		}
		data, readErr := io.ReadAll(resp.Body)
		if readErr != nil {
			return fmt.Errorf("mount service error: %s (failed to read body: %v)", resp.Status, readErr)
		}
		return fmt.Errorf("mount service error: %s (%s)", resp.Status, string(data))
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
