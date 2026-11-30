package sandbox

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Engine is the part of the Docker Engine API sandboxd uses.
type Engine interface {
	Create(ctx context.Context, spec ContainerSpec) (id string, err error)
	Start(ctx context.Context, id string) error
	// AttachStdin opens a raw stdin stream to container id before Start so bytes can be piped in.
	AttachStdin(ctx context.Context, id string) (io.WriteCloser, error)
	// Wait blocks until the container stops and returns its exit code. It returns ctx's error
	// when ctx ends first; the container keeps running until removed.
	Wait(ctx context.Context, id string) (exitCode int, err error)
	// Logs returns up to max bytes of the container's stdout and stderr, and whether there was
	// more.
	Logs(ctx context.Context, id string, max int) (out []byte, truncated bool, err error)
	// StdoutLogs returns up to max bytes of the container's stdout only, and whether there was more.
	StdoutLogs(ctx context.Context, id string, max int) (out []byte, truncated bool, err error)
	// Remove kills the container if it runs and deletes it with its anonymous volumes. A container
	// that is already gone is not an error.
	Remove(ctx context.Context, id string) error
	// MountSource returns the host path mounted at destination in container.
	MountSource(ctx context.Context, container, destination string) (string, error)
	ImageExists(ctx context.Context, image string) (bool, error)
}

// ContainerSpec is the body of POST /containers/create, limited to the fields sandboxd sets.
type ContainerSpec struct {
	Image           string            `json:"Image"`
	Cmd             []string          `json:"Cmd"`
	Env             []string          `json:"Env,omitempty"`
	User            string            `json:"User"`
	WorkingDir      string            `json:"WorkingDir"`
	NetworkDisabled bool              `json:"NetworkDisabled"`
	AttachStdin     bool              `json:"AttachStdin,omitempty"`
	OpenStdin       bool              `json:"OpenStdin,omitempty"`
	StdinOnce       bool              `json:"StdinOnce,omitempty"`
	Labels          map[string]string `json:"Labels"`
	HostConfig      HostConfig        `json:"HostConfig"`
}

// HostConfig holds the isolation and resource settings of a run.
type HostConfig struct {
	NetworkMode    string            `json:"NetworkMode"`
	ReadonlyRootfs bool              `json:"ReadonlyRootfs"`
	Binds          []string          `json:"Binds"`
	Tmpfs          map[string]string `json:"Tmpfs"`
	CapDrop        []string          `json:"CapDrop"`
	SecurityOpt    []string          `json:"SecurityOpt"`
	Memory         int64             `json:"Memory"`
	MemorySwap     int64             `json:"MemorySwap"`
	NanoCPUs       int64             `json:"NanoCpus"`
	PidsLimit      int64             `json:"PidsLimit"`
}

// Docker talks to the Docker Engine API over a Unix socket.
type Docker struct {
	socket string
	client *http.Client
}

// NewDocker returns an Engine using the daemon listening on socket, such as
// /var/run/docker.sock.
func NewDocker(socket string) *Docker {
	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", socket)
		},
	}
	return &Docker{socket: socket, client: &http.Client{Transport: transport}}
}

// apiError is the error body the Engine API returns.
type apiError struct {
	Message string `json:"message"`
}

func (d *Docker) do(ctx context.Context, method, path string, body any, out any, ok ...int) (int, error) {
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return 0, err
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://docker"+path, reader)
	if err != nil {
		return 0, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := d.client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	for _, code := range ok {
		if resp.StatusCode == code {
			if out != nil {
				if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(out); err != nil {
					return resp.StatusCode, fmt.Errorf("decode %s %s: %w", method, path, err)
				}
			}
			return resp.StatusCode, nil
		}
	}
	var e apiError
	_ = json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&e)
	return resp.StatusCode, fmt.Errorf("%s %s: %d %s", method, path, resp.StatusCode, e.Message)
}

func (d *Docker) Create(ctx context.Context, spec ContainerSpec) (string, error) {
	var out struct {
		ID string `json:"Id"`
	}
	if _, err := d.do(ctx, http.MethodPost, "/containers/create", spec, &out, http.StatusCreated); err != nil {
		return "", err
	}
	if out.ID == "" {
		return "", errors.New("create container: no ID returned")
	}
	return out.ID, nil
}

func (d *Docker) Start(ctx context.Context, id string) error {
	_, err := d.do(ctx, http.MethodPost, "/containers/"+url.PathEscape(id)+"/start", nil, nil, http.StatusNoContent, http.StatusNotModified)
	return err
}

func (d *Docker) Wait(ctx context.Context, id string) (int, error) {
	var out struct {
		StatusCode int `json:"StatusCode"`
		Error      *struct {
			Message string `json:"Message"`
		} `json:"Error"`
	}
	_, err := d.do(ctx, http.MethodPost, "/containers/"+url.PathEscape(id)+"/wait?condition=not-running", nil, &out, http.StatusOK)
	if err != nil {
		if ctx.Err() != nil {
			return 0, ctx.Err()
		}
		return 0, err
	}
	if out.Error != nil && out.Error.Message != "" {
		return 0, fmt.Errorf("wait: %s", out.Error.Message)
	}
	return out.StatusCode, nil
}

// AttachStdin upgrades a connection to POST /containers/{id}/attach?stream=1&stdin=1 so the
// caller can stream stdin bytes and signal EOF on Close.
func (d *Docker) AttachStdin(ctx context.Context, id string) (io.WriteCloser, error) {
	var dialer net.Dialer
	conn, err := dialer.DialContext(ctx, "unix", d.socket)
	if err != nil {
		return nil, fmt.Errorf("dial docker socket for attach: %w", err)
	}
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}
	reqLine := fmt.Sprintf("POST /containers/%s/attach?stream=1&stdin=1 HTTP/1.1\r\nHost: docker\r\nConnection: Upgrade\r\nUpgrade: tcp\r\n\r\n", url.PathEscape(id))
	if _, err := io.WriteString(conn, reqLine); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("write attach request: %w", err)
	}
	br := bufio.NewReader(conn)
	statusLine, err := br.ReadString('\n')
	if err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("read attach status: %w", err)
	}
	if !strings.Contains(statusLine, " 101 ") && !strings.Contains(statusLine, " 200 ") {
		_ = conn.Close()
		return nil, fmt.Errorf("attach rejected: %s", strings.TrimSpace(statusLine))
	}
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			_ = conn.Close()
			return nil, fmt.Errorf("read attach headers: %w", err)
		}
		if line == "\r\n" || line == "\n" {
			break
		}
	}
	_ = conn.SetDeadline(time.Time{})
	return &attachWriteCloser{conn: conn}, nil
}

type attachWriteCloser struct {
	conn net.Conn
}

func (a *attachWriteCloser) Write(p []byte) (int, error) {
	return a.conn.Write(p)
}

func (a *attachWriteCloser) Close() error {
	if cw, ok := a.conn.(interface{ CloseWrite() error }); ok {
		_ = cw.CloseWrite()
	}
	return a.conn.Close()
}

// Logs reads the multiplexed log stream of a container without a TTY: frames of an 8-byte header
// (stream type, three zero bytes, big-endian payload size) followed by the payload.
func (d *Docker) Logs(ctx context.Context, id string, max int) ([]byte, bool, error) {
	return d.readLogs(ctx, id, "stdout=1&stderr=1", max)
}

// StdoutLogs reads up to max bytes of stdout only from a container without a TTY.
func (d *Docker) StdoutLogs(ctx context.Context, id string, max int) ([]byte, bool, error) {
	return d.readLogs(ctx, id, "stdout=1&stderr=0", max)
}

func (d *Docker) readLogs(ctx context.Context, id, query string, max int) ([]byte, bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		"http://docker/containers/"+url.PathEscape(id)+"/logs?"+query, nil)
	if err != nil {
		return nil, false, err
	}
	resp, err := d.client.Do(req)
	if err != nil {
		return nil, false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		var e apiError
		_ = json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&e)
		return nil, false, fmt.Errorf("logs: %d %s", resp.StatusCode, e.Message)
	}
	return demux(resp.Body, max)
}

func demux(r io.Reader, max int) ([]byte, bool, error) {
	var out bytes.Buffer
	var header [8]byte
	for {
		if _, err := io.ReadFull(r, header[:]); err != nil {
			if errors.Is(err, io.EOF) {
				return out.Bytes(), false, nil
			}
			return nil, false, fmt.Errorf("read log frame: %w", err)
		}
		size := int64(binary.BigEndian.Uint32(header[4:]))
		room := int64(max - out.Len())
		if size > room {
			if _, err := io.CopyN(&out, r, room); err != nil {
				return nil, false, fmt.Errorf("read log frame: %w", err)
			}
			return out.Bytes(), true, nil
		}
		if _, err := io.CopyN(&out, r, size); err != nil {
			return nil, false, fmt.Errorf("read log frame: %w", err)
		}
	}
}

func (d *Docker) Remove(ctx context.Context, id string) error {
	_, err := d.do(ctx, http.MethodDelete, "/containers/"+url.PathEscape(id)+"?force=1&v=1", nil, nil,
		http.StatusNoContent, http.StatusNotFound)
	return err
}

func (d *Docker) MountSource(ctx context.Context, container, destination string) (string, error) {
	var out struct {
		Mounts []struct {
			Source      string `json:"Source"`
			Destination string `json:"Destination"`
		} `json:"Mounts"`
	}
	if _, err := d.do(ctx, http.MethodGet, "/containers/"+url.PathEscape(container)+"/json", nil, &out, http.StatusOK); err != nil {
		return "", err
	}
	for _, m := range out.Mounts {
		if m.Destination == destination {
			return m.Source, nil
		}
	}
	return "", fmt.Errorf("container %s has no mount at %s", container, destination)
}

func (d *Docker) ImageExists(ctx context.Context, image string) (bool, error) {
	code, err := d.do(ctx, http.MethodGet, "/images/"+url.PathEscape(image)+"/json", nil, nil, http.StatusOK, http.StatusNotFound)
	if err != nil {
		return false, err
	}
	return code == http.StatusOK, nil
}
