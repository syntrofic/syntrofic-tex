package texexec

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

type dockerAPIClient struct {
	socket string
	http   *http.Client
}

func newDockerAPIClient(socket string) *dockerAPIClient {
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, "unix", socket)
		},
		DisableCompression:  true,
		MaxIdleConns:        16,
		MaxIdleConnsPerHost: 16,
		IdleConnTimeout:     30 * time.Second,
	}
	return &dockerAPIClient{
		socket: socket,
		http:   &http.Client{Transport: transport},
	}
}

func (c *dockerAPIClient) closeIdle() {
	if c != nil && c.http != nil {
		c.http.CloseIdleConnections()
	}
}

type dockerLogConfig struct {
	Type string `json:"Type"`
}

type dockerHostConfig struct {
	Runtime        string            `json:"Runtime,omitempty"`
	NetworkMode    string            `json:"NetworkMode,omitempty"`
	IpcMode        string            `json:"IpcMode,omitempty"`
	ReadonlyRootfs bool              `json:"ReadonlyRootfs,omitempty"`
	CapDrop        []string          `json:"CapDrop,omitempty"`
	SecurityOpt    []string          `json:"SecurityOpt,omitempty"`
	NanoCpus       int64             `json:"NanoCpus,omitempty"`
	Memory         int64             `json:"Memory,omitempty"`
	MemorySwap     int64             `json:"MemorySwap,omitempty"`
	PidsLimit      int64             `json:"PidsLimit,omitempty"`
	LogConfig      *dockerLogConfig  `json:"LogConfig,omitempty"`
	Binds          []string          `json:"Binds,omitempty"`
	Tmpfs          map[string]string `json:"Tmpfs,omitempty"`
}

type dockerContainerConfig struct {
	Image           string           `json:"Image"`
	User            string           `json:"User,omitempty"`
	OpenStdin       bool             `json:"OpenStdin,omitempty"`
	StdinOnce       bool             `json:"StdinOnce,omitempty"`
	AttachStdin     bool             `json:"AttachStdin,omitempty"`
	AttachStdout    bool             `json:"AttachStdout,omitempty"`
	AttachStderr    bool             `json:"AttachStderr,omitempty"`
	Env             []string         `json:"Env,omitempty"`
	Entrypoint      []string         `json:"Entrypoint,omitempty"`
	Cmd             []string         `json:"Cmd,omitempty"`
	NetworkDisabled bool             `json:"NetworkDisabled,omitempty"`
	HostConfig      dockerHostConfig `json:"HostConfig"`
}

func (c *dockerAPIClient) doJSON(ctx context.Context, method, reqPath string, payload any, out any) (int, []byte, error) {
	var body io.Reader
	if payload != nil {
		encoded, err := json.Marshal(payload)
		if err != nil {
			return 0, nil, err
		}
		body = bytes.NewReader(encoded)
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://docker"+reqPath, body)
	if err != nil {
		return 0, nil, err
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return resp.StatusCode, nil, err
	}
	if resp.StatusCode >= 400 {
		return resp.StatusCode, raw, fmt.Errorf("docker API %s %s: HTTP %d: %s", method, reqPath, resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	if out != nil && len(raw) > 0 {
		if err := json.Unmarshal(raw, out); err != nil {
			return resp.StatusCode, raw, err
		}
	}
	return resp.StatusCode, raw, nil
}

type dockerEngineInfo struct {
	OSType      string                     `json:"OSType"`
	Runtimes    map[string]json.RawMessage `json:"Runtimes"`
	MemoryLimit bool                       `json:"MemoryLimit"`
	SwapLimit   bool                       `json:"SwapLimit"`
	CPUQuota    bool                       `json:"CpuCfsQuota"`
	PidsLimit   bool                       `json:"PidsLimit"`
}

func (c *dockerAPIClient) engineInfo(ctx context.Context) (dockerEngineInfo, error) {
	var info dockerEngineInfo
	_, _, err := c.doJSON(ctx, http.MethodGet, "/info", nil, &info)
	return info, err
}

func (c *dockerAPIClient) imageExists(ctx context.Context, ref string) error {
	escaped := strings.ReplaceAll(url.PathEscape(ref), "%2F", "/")
	_, _, err := c.doJSON(ctx, http.MethodGet, "/images/"+escaped+"/json", nil, nil)
	return err
}

func (c *dockerAPIClient) createContainer(ctx context.Context, name string, cfg dockerContainerConfig) (string, error) {
	reqPath := "/containers/create"
	if name != "" {
		reqPath += "?name=" + url.QueryEscape(name)
	}
	var created struct {
		ID string `json:"Id"`
	}
	if _, _, err := c.doJSON(ctx, http.MethodPost, reqPath, cfg, &created); err != nil {
		return "", err
	}
	if created.ID == "" {
		return "", errors.New("docker API returned empty container ID")
	}
	return created.ID, nil
}

func (c *dockerAPIClient) startContainer(ctx context.Context, id string) error {
	_, _, err := c.doJSON(ctx, http.MethodPost, "/containers/"+url.PathEscape(id)+"/start", nil, nil)
	return err
}

func (c *dockerAPIClient) containerRunning(ctx context.Context, id string) bool {
	var inspected struct {
		State struct {
			Running bool `json:"Running"`
		} `json:"State"`
	}
	_, _, err := c.doJSON(ctx, http.MethodGet, "/containers/"+url.PathEscape(id)+"/json", nil, &inspected)
	return err == nil && inspected.State.Running
}

func (c *dockerAPIClient) waitContainer(ctx context.Context, id string) (int, error) {
	var result struct {
		StatusCode int `json:"StatusCode"`
		Error      *struct {
			Message string `json:"Message"`
		} `json:"Error"`
	}
	_, _, err := c.doJSON(ctx, http.MethodPost, "/containers/"+url.PathEscape(id)+"/wait", nil, &result)
	if err != nil {
		return -1, err
	}
	if result.Error != nil && result.Error.Message != "" {
		return result.StatusCode, errors.New(result.Error.Message)
	}
	return result.StatusCode, nil
}

func (c *dockerAPIClient) removeContainer(ctx context.Context, id string) error {
	status, _, err := c.doJSON(ctx, http.MethodDelete, "/containers/"+url.PathEscape(id)+"?force=1&v=1", nil, nil)
	if status == http.StatusNotFound {
		return nil
	}
	return err
}

// streamContainer attaches to a container over a raw Unix socket upgrade, optionally
// starting it before reading multiplexed stdout/stderr frames and writing stdin.
func (c *dockerAPIClient) streamContainer(
	ctx context.Context,
	id string,
	startAfterAttach bool,
	writeStdin func(io.Writer) error,
	stdout io.Writer,
	stderr io.Writer,
) error {
	if stdout == nil {
		stdout = io.Discard
	}
	if stderr == nil {
		stderr = io.Discard
	}
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	conn, err := dialer.DialContext(ctx, "unix", c.socket)
	if err != nil {
		return err
	}
	defer conn.Close()
	stopCancel := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stopCancel()

	attachQuery := "stream=1&stdout=1&stderr=1"
	if writeStdin != nil {
		attachQuery += "&stdin=1"
	}
	attachURL := "/containers/" + url.PathEscape(id) + "/attach?" + attachQuery
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://docker"+attachURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "tcp")
	if err := req.Write(conn); err != nil {
		return err
	}

	br := bufio.NewReaderSize(conn, 32<<10)
	resp, err := http.ReadResponse(br, req)
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusSwitchingProtocols && resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
		return fmt.Errorf("docker attach %s: HTTP %d: %s", id, resp.StatusCode, strings.TrimSpace(string(body)))
	}

	if startAfterAttach {
		if err := c.startContainer(ctx, id); err != nil {
			return err
		}
	}

	var stdinErrCh chan error
	if writeStdin != nil {
		stdinErrCh = make(chan error, 1)
		go func() {
			werr := writeStdin(conn)
			if cw, ok := conn.(interface{ CloseWrite() error }); ok {
				_ = cw.CloseWrite()
			}
			stdinErrCh <- werr
		}()
	}

	streamErr := demuxDockerStream(br, stdout, stderr)
	var stdinErr error
	if stdinErrCh != nil {
		stdinErr = <-stdinErrCh
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}

	exitCode, waitErr := c.waitContainer(ctx, id)
	if waitErr != nil {
		return waitErr
	}
	if exitCode != 0 {
		return fmt.Errorf("container exited with status %d", exitCode)
	}
	if streamErr != nil {
		return streamErr
	}
	return stdinErr
}

func (c *dockerAPIClient) execContainer(
	ctx context.Context,
	containerID string,
	cmd []string,
	writeStdin func(io.Writer) error,
	stdout io.Writer,
	stderr io.Writer,
) error {
	if stdout == nil {
		stdout = io.Discard
	}
	if stderr == nil {
		stderr = io.Discard
	}
	var created struct {
		ID string `json:"Id"`
	}
	execCfg := struct {
		AttachStdin  bool     `json:"AttachStdin"`
		AttachStdout bool     `json:"AttachStdout"`
		AttachStderr bool     `json:"AttachStderr"`
		Cmd          []string `json:"Cmd"`
	}{
		AttachStdin:  writeStdin != nil,
		AttachStdout: true,
		AttachStderr: true,
		Cmd:          cmd,
	}
	if _, _, err := c.doJSON(ctx, http.MethodPost, "/containers/"+url.PathEscape(containerID)+"/exec", execCfg, &created); err != nil {
		return err
	}
	if created.ID == "" {
		return errors.New("docker API returned empty exec ID")
	}

	dialer := &net.Dialer{Timeout: 5 * time.Second}
	conn, err := dialer.DialContext(ctx, "unix", c.socket)
	if err != nil {
		return err
	}
	defer conn.Close()
	stopCancel := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stopCancel()

	startBody := []byte(`{"Detach":false,"Tty":false}`)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://docker/exec/"+url.PathEscape(created.ID)+"/start", bytes.NewReader(startBody))
	if err != nil {
		return err
	}
	req.ContentLength = int64(len(startBody))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "tcp")
	if err := req.Write(conn); err != nil {
		return err
	}

	br := bufio.NewReaderSize(conn, 32<<10)
	resp, err := http.ReadResponse(br, req)
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusSwitchingProtocols && resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
		return fmt.Errorf("docker exec %s: HTTP %d: %s", created.ID, resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var stdinErrCh chan error
	if writeStdin != nil {
		stdinErrCh = make(chan error, 1)
		go func() {
			werr := writeStdin(conn)
			if cw, ok := conn.(interface{ CloseWrite() error }); ok {
				_ = cw.CloseWrite()
			}
			stdinErrCh <- werr
		}()
	}

	streamErr := demuxDockerStream(br, stdout, stderr)
	var stdinErr error
	if stdinErrCh != nil {
		stdinErr = <-stdinErrCh
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}

	for attempt := 0; attempt < 20; attempt++ {
		var inspected struct {
			Running  bool `json:"Running"`
			ExitCode int  `json:"ExitCode"`
		}
		if _, _, err := c.doJSON(ctx, http.MethodGet, "/exec/"+url.PathEscape(created.ID)+"/json", nil, &inspected); err != nil {
			return err
		}
		if !inspected.Running {
			if inspected.ExitCode != 0 {
				return fmt.Errorf("container exec exited with status %d", inspected.ExitCode)
			}
			if streamErr != nil {
				return streamErr
			}
			return stdinErr
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(10 * time.Millisecond):
		}
	}
	return errors.New("container exec did not finalize")
}

func demuxDockerStream(r *bufio.Reader, stdout, stderr io.Writer) error {
	var header [8]byte
	for {
		_, err := io.ReadFull(r, header[:])
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		size := int64(binary.BigEndian.Uint32(header[4:8]))
		if size == 0 {
			continue
		}
		target := io.Discard
		switch header[0] {
		case 1:
			target = stdout
		case 2:
			target = stderr
		}
		if _, err := io.CopyN(target, r, size); err != nil {
			return err
		}
	}
}
