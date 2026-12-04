package mountmanager

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
)

func TestClientTakeoverMapsNotFoundToUnsupported(t *testing.T) {
	socket := filepath.Join(t.TempDir(), "mount.sock")
	l, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewUnstartedServer(http.NotFoundHandler())
	server.Listener = l
	server.Start()
	defer server.Close()

	client, err := NewClient("unix://" + socket)
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.Takeover(&MountRequest{VolumeID: "v"})
	if !errors.Is(err, ErrTakeoverUnsupported) {
		t.Fatalf("takeover on a service without the route: %v, want ErrTakeoverUnsupported", err)
	}
	// Other requests keep their errors.
	if _, err := client.Mount(&MountRequest{VolumeID: "v"}); err == nil || errors.Is(err, ErrTakeoverUnsupported) {
		t.Fatalf("mount error %v", err)
	}
}

func TestClientTakeoverReturnsTheServiceError(t *testing.T) {
	socket := filepath.Join(t.TempDir(), "mount.sock")
	l, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		fmt.Fprint(w, `{"error":"takeover refused"}`)
	}))
	server.Listener = l
	server.Start()
	defer server.Close()
	client, _ := NewClient("unix://" + socket)
	_, err = client.Takeover(&MountRequest{VolumeID: "v"})
	if err == nil || errors.Is(err, ErrTakeoverUnsupported) || err.Error() != "takeover refused" {
		t.Fatalf("takeover = %v, want the service's error", err)
	}
	if client.takeoverClient.Timeout != takeoverRequestTimeout || client.httpClient.Timeout == takeoverRequestTimeout {
		t.Errorf("timeouts: takeover %v, others %v", client.takeoverClient.Timeout, client.httpClient.Timeout)
	}
}

// SupportsTakeover tells a service that knows the request (it refuses the
// empty probe as invalid) from an older one (404).
func TestClientSupportsTakeover(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		want   bool
	}{
		{name: "knows it", status: http.StatusInternalServerError, want: true},
		{name: "older service", status: http.StatusNotFound, want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			endpoint := serveTakeoverStatus(t, tc.status)
			client, err := NewClient(endpoint)
			if err != nil {
				t.Fatal(err)
			}
			got, err := client.SupportsTakeover()
			if err != nil || got != tc.want {
				t.Fatalf("SupportsTakeover = %v, %v; want %v", got, err, tc.want)
			}
		})
	}
}

// serveTakeoverStatus serves a mount service that answers every request with
// status, and returns its endpoint.
func serveTakeoverStatus(t *testing.T, status int) string {
	t.Helper()
	socket := filepath.Join(t.TempDir(), "mount.sock")
	l, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
		fmt.Fprint(w, `{"error":"volume id is required"}`)
	}))
	server.Listener = l
	server.Start()
	t.Cleanup(server.Close)
	return "unix://" + socket
}
