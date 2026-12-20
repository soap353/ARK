package docker

import (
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
	"runtime"
	"strconv"
	"strings"
)

const defaultAPIVersion = "v1.41"

// ContainerSummary is a lightweight container entry returned by the Engine REST API.
type ContainerSummary struct {
	ID      string            `json:"Id"`
	Names   []string          `json:"Names"`
	Image   string            `json:"Image"`
	State   string            `json:"State"`
	Status  string            `json:"Status"`
	Created int64             `json:"Created"`
	Labels  map[string]string `json:"Labels"`
	Ports   []containerPort   `json:"Ports"`
}

type containerPort struct {
	IP          string `json:"IP,omitempty"`
	PrivatePort uint16 `json:"PrivatePort"`
	PublicPort  uint16 `json:"PublicPort,omitempty"`
	Type        string `json:"Type"`
}

type apiError struct {
	StatusCode int
	Message    string
}

func (e *apiError) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("docker api HTTP %d: %s", e.StatusCode, e.Message)
	}
	return fmt.Sprintf("docker api HTTP %d", e.StatusCode)
}

type restClient struct {
	httpClient *http.Client
	baseURL    string
	host       string
}

func newRESTClient(host string) (*restClient, error) {
	host = strings.TrimSpace(host)
	if host == "" {
		if runtime.GOOS == "windows" {
			host = "npipe:////./pipe/docker_engine"
		} else {
			host = "unix:///var/run/docker.sock"
		}
	}

	var (
		transport *http.Transport
		baseURL   string
	)

	switch {
	case strings.HasPrefix(host, "unix://"):
		sockPath := strings.TrimPrefix(host, "unix://")
		if sockPath == "" {
			return nil, fmt.Errorf("invalid unix socket host %q", host)
		}
		dialer := &net.Dialer{}
		transport = &http.Transport{
			DisableCompression: true,
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return dialer.DialContext(ctx, "unix", sockPath)
			},
		}
		baseURL = "http://docker"

	case strings.HasPrefix(host, "npipe://"):
		pipePath := normalizePipePath(host)
		transport = &http.Transport{
			DisableCompression: true,
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return dialNamedPipe(ctx, pipePath)
			},
		}
		baseURL = "http://docker"

	case strings.HasPrefix(host, "tcp://"):
		baseURL = "http://" + strings.TrimRight(strings.TrimPrefix(host, "tcp://"), "/")
		transport = &http.Transport{DisableCompression: true}

	case strings.HasPrefix(host, "http://"), strings.HasPrefix(host, "https://"):
		baseURL = strings.TrimRight(host, "/")
		transport = &http.Transport{DisableCompression: true}

	default:
		return nil, fmt.Errorf("unsupported container host scheme: %q", host)
	}

	return &restClient{
		httpClient: &http.Client{Transport: transport},
		baseURL:    baseURL,
		host:       host,
	}, nil
}

func normalizePipePath(host string) string {
	p := strings.TrimPrefix(host, "npipe://")
	p = strings.ReplaceAll(p, "/", `\`)
	return `\\` + strings.TrimLeft(p, `\`)
}

func (r *restClient) Close() error {
	if r == nil || r.httpClient == nil {
		return nil
	}
	if tr, ok := r.httpClient.Transport.(*http.Transport); ok {
		tr.CloseIdleConnections()
	}
	return nil
}

func (r *restClient) endpoint(path string, query url.Values) string {
	u := r.baseURL + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	return u
}

func (r *restClient) doRaw(ctx context.Context, method, path string, query url.Values, body io.Reader, contentType string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, r.endpoint(path, query), body)
	if err != nil {
		return nil, err
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	return r.httpClient.Do(req)
}

func (r *restClient) doJSON(ctx context.Context, method, path string, query url.Values, body any, out any) error {
	var (
		bodyReader  io.Reader
		contentType string
	)
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return err
		}
		bodyReader = bytes.NewReader(raw)
		contentType = "application/json"
	}

	resp, err := r.doRaw(ctx, method, path, query, bodyReader, contentType)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		return parseAPIError(resp)
	}
	if out != nil && resp.StatusCode != http.StatusNoContent && resp.StatusCode != http.StatusNotModified {
		return json.NewDecoder(resp.Body).Decode(out)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	return nil
}

func parseAPIError(resp *http.Response) error {
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 16*1024))
	var payload struct {
		Message string `json:"message"`
	}
	if err := json.Unmarshal(raw, &payload); err == nil && strings.TrimSpace(payload.Message) != "" {
		return &apiError{StatusCode: resp.StatusCode, Message: strings.TrimSpace(payload.Message)}
	}
	return &apiError{StatusCode: resp.StatusCode, Message: strings.TrimSpace(string(raw))}
}

func encodeFilters(filters map[string][]string) url.Values {
	q := url.Values{}
	if len(filters) > 0 {
		if raw, err := json.Marshal(filters); err == nil {
			q.Set("filters", string(raw))
		}
	}
	return q
}

func (r *restClient) ping(ctx context.Context) error {
	resp, err := r.doRaw(ctx, http.MethodGet, "/_ping", nil, nil, "")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return parseAPIError(resp)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	return nil
}

type versionResponse struct {
	Platform struct {
		Name string `json:"Name"`
	} `json:"Platform"`
	Components []struct {
		Name string `json:"Name"`
	} `json:"Components"`
}

func (r *restClient) serverVersion(ctx context.Context) (*versionResponse, error) {
	var ver versionResponse
	if err := r.doJSON(ctx, http.MethodGet, "/"+defaultAPIVersion+"/version", nil, nil, &ver); err != nil {
		return nil, err
	}
	return &ver, nil
}

type infoResponse struct {
	Name            string `json:"Name"`
	OperatingSystem string `json:"OperatingSystem"`
	InitBinary      string `json:"InitBinary"`
	ServerVersion   string `json:"ServerVersion"`
}

func (r *restClient) info(ctx context.Context) (*infoResponse, error) {
	var inf infoResponse
	if err := r.doJSON(ctx, http.MethodGet, "/"+defaultAPIVersion+"/info", nil, nil, &inf); err != nil {
		return nil, err
	}
	return &inf, nil
}

type networkSummary struct {
	Name string `json:"Name"`
	ID   string `json:"Id"`
}

type networkCreateRequest struct {
	Name   string            `json:"Name"`
	Driver string            `json:"Driver,omitempty"`
	Labels map[string]string `json:"Labels,omitempty"`
}

func (r *restClient) networkList(ctx context.Context, filters map[string][]string) ([]networkSummary, error) {
	var nets []networkSummary
	if err := r.doJSON(ctx, http.MethodGet, "/"+defaultAPIVersion+"/networks", encodeFilters(filters), nil, &nets); err != nil {
		return nil, err
	}
	return nets, nil
}

func (r *restClient) networkCreate(ctx context.Context, req networkCreateRequest) error {
	return r.doJSON(ctx, http.MethodPost, "/"+defaultAPIVersion+"/networks/create", nil, req, nil)
}

func (r *restClient) networkRemove(ctx context.Context, id string) error {
	return r.doJSON(ctx, http.MethodDelete, "/"+defaultAPIVersion+"/networks/"+url.PathEscape(id), nil, nil, nil)
}

func splitImageRef(ref string) (fromImage, tag string) {
	if strings.Contains(ref, "@") {
		return ref, ""
	}
	lastSlash := strings.LastIndex(ref, "/")
	lastColon := strings.LastIndex(ref, ":")
	if lastColon > lastSlash {
		return ref[:lastColon], ref[lastColon+1:]
	}
	return ref, "latest"
}

func (r *restClient) imagePull(ctx context.Context, imageName string) error {
	fromImage, tag := splitImageRef(imageName)
	q := url.Values{}
	q.Set("fromImage", fromImage)
	if tag != "" {
		q.Set("tag", tag)
	}
	resp, err := r.doRaw(ctx, http.MethodPost, "/"+defaultAPIVersion+"/images/create", q, nil, "")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return parseAPIError(resp)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	return nil
}

func (r *restClient) imageInspect(ctx context.Context, imageName string) error {
	return r.doJSON(ctx, http.MethodGet, "/"+defaultAPIVersion+"/images/"+url.PathEscape(imageName)+"/json", nil, nil, nil)
}

func (r *restClient) imageRemove(ctx context.Context, imageName string, force, pruneChildren bool) error {
	q := url.Values{}
	if force {
		q.Set("force", "true")
	}
	if !pruneChildren {
		q.Set("noprune", "true")
	}
	return r.doJSON(ctx, http.MethodDelete, "/"+defaultAPIVersion+"/images/"+url.PathEscape(imageName), q, nil, nil)
}

func (r *restClient) imageSave(ctx context.Context, imageNames []string, out io.Writer) error {
	q := url.Values{}
	for _, name := range imageNames {
		q.Add("names", name)
	}
	resp, err := r.doRaw(ctx, http.MethodGet, "/"+defaultAPIVersion+"/images/get", q, nil, "")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return parseAPIError(resp)
	}
	_, err = io.Copy(out, resp.Body)
	return err
}

func (r *restClient) imageLoad(ctx context.Context, input io.Reader) error {
	resp, err := r.doRaw(ctx, http.MethodPost, "/"+defaultAPIVersion+"/images/load", nil, input, "application/x-tar")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return parseAPIError(resp)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	return nil
}

func (r *restClient) volumeRemove(ctx context.Context, name string, force bool) error {
	q := url.Values{}
	if force {
		q.Set("force", "true")
	}
	return r.doJSON(ctx, http.MethodDelete, "/"+defaultAPIVersion+"/volumes/"+url.PathEscape(name), q, nil, nil)
}

type portBinding struct {
	HostIP   string `json:"HostIp,omitempty"`
	HostPort string `json:"HostPort,omitempty"`
}

type logConfig struct {
	Type   string            `json:"Type,omitempty"`
	Config map[string]string `json:"Config,omitempty"`
}

type restartPolicy struct {
	Name string `json:"Name,omitempty"`
}

type hostConfig struct {
	Binds         []string                 `json:"Binds,omitempty"`
	PortBindings  map[string][]portBinding `json:"PortBindings,omitempty"`
	RestartPolicy restartPolicy            `json:"RestartPolicy,omitempty"`
	ExtraHosts    []string                 `json:"ExtraHosts,omitempty"`
	LogConfig     *logConfig               `json:"LogConfig,omitempty"`
	Memory        int64                    `json:"Memory,omitempty"`
	MemorySwap    int64                    `json:"MemorySwap,omitempty"`
}

type networkingConfig struct {
	EndpointsConfig map[string]struct{} `json:"EndpointsConfig,omitempty"`
}

type containerCreateRequest struct {
	Image            string                `json:"Image"`
	Cmd              []string              `json:"Cmd,omitempty"`
	Env              []string              `json:"Env,omitempty"`
	ExposedPorts     map[string]struct{}   `json:"ExposedPorts,omitempty"`
	Labels           map[string]string     `json:"Labels,omitempty"`
	HostConfig       *hostConfig           `json:"HostConfig,omitempty"`
	NetworkingConfig *networkingConfig     `json:"NetworkingConfig,omitempty"`
}

type containerCreateResponse struct {
	ID string `json:"Id"`
}

type containerState struct {
	Status     string `json:"Status"`
	Running    bool   `json:"Running"`
	Paused     bool   `json:"Paused"`
	Restarting bool   `json:"Restarting"`
}

type containerConfig struct {
	Image  string            `json:"Image"`
	Tty    bool              `json:"Tty"`
	Labels map[string]string `json:"Labels"`
}

type endpointSettings struct {
	IPAddress string `json:"IPAddress"`
}

type networkSettings struct {
	IPAddress string                       `json:"IPAddress"`
	Ports     map[string][]portBinding     `json:"Ports"`
	Networks  map[string]*endpointSettings `json:"Networks"`
}

type containerInspectResponse struct {
	ID              string           `json:"Id"`
	Name            string           `json:"Name"`
	Created         string           `json:"Created"`
	State           *containerState  `json:"State"`
	Config          *containerConfig `json:"Config"`
	NetworkSettings *networkSettings `json:"NetworkSettings"`
}

type cpuUsage struct {
	TotalUsage  uint64   `json:"total_usage"`
	PercpuUsage []uint64 `json:"percpu_usage"`
}

type cpuStats struct {
	CPUUsage    cpuUsage `json:"cpu_usage"`
	SystemUsage uint64   `json:"system_cpu_usage"`
	OnlineCPUs  uint32   `json:"online_cpus"`
}

type memoryStats struct {
	Usage uint64 `json:"usage"`
	Limit uint64 `json:"limit"`
}

type networkIOStats struct {
	RxBytes uint64 `json:"rx_bytes"`
	TxBytes uint64 `json:"tx_bytes"`
}

type containerStatsResponse struct {
	CPUStats    cpuStats                  `json:"cpu_stats"`
	PreCPUStats cpuStats                  `json:"precpu_stats"`
	MemoryStats memoryStats               `json:"memory_stats"`
	Networks    map[string]networkIOStats `json:"networks"`
}

func (r *restClient) containerList(ctx context.Context, all bool, filters map[string][]string) ([]ContainerSummary, error) {
	q := encodeFilters(filters)
	if all {
		q.Set("all", "true")
	}
	var list []ContainerSummary
	if err := r.doJSON(ctx, http.MethodGet, "/"+defaultAPIVersion+"/containers/json", q, nil, &list); err != nil {
		return nil, err
	}
	return list, nil
}

func (r *restClient) containerInspect(ctx context.Context, id string) (*containerInspectResponse, error) {
	var resp containerInspectResponse
	if err := r.doJSON(ctx, http.MethodGet, "/"+defaultAPIVersion+"/containers/"+url.PathEscape(id)+"/json", nil, nil, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

func (r *restClient) containerCreate(ctx context.Context, name string, req containerCreateRequest) (string, error) {
	q := url.Values{}
	if name != "" {
		q.Set("name", name)
	}
	var resp containerCreateResponse
	if err := r.doJSON(ctx, http.MethodPost, "/"+defaultAPIVersion+"/containers/create", q, req, &resp); err != nil {
		return "", err
	}
	return resp.ID, nil
}

func (r *restClient) containerStart(ctx context.Context, id string) error {
	return r.doJSON(ctx, http.MethodPost, "/"+defaultAPIVersion+"/containers/"+url.PathEscape(id)+"/start", nil, nil, nil)
}

func (r *restClient) containerStop(ctx context.Context, id string, timeoutSec int) error {
	q := url.Values{}
	if timeoutSec > 0 {
		q.Set("t", strconv.Itoa(timeoutSec))
	}
	return r.doJSON(ctx, http.MethodPost, "/"+defaultAPIVersion+"/containers/"+url.PathEscape(id)+"/stop", q, nil, nil)
}

func (r *restClient) containerRestart(ctx context.Context, id string, timeoutSec int) error {
	q := url.Values{}
	if timeoutSec > 0 {
		q.Set("t", strconv.Itoa(timeoutSec))
	}
	return r.doJSON(ctx, http.MethodPost, "/"+defaultAPIVersion+"/containers/"+url.PathEscape(id)+"/restart", q, nil, nil)
}

func (r *restClient) containerKill(ctx context.Context, id, signal string) error {
	q := url.Values{}
	if signal != "" {
		q.Set("signal", signal)
	}
	return r.doJSON(ctx, http.MethodPost, "/"+defaultAPIVersion+"/containers/"+url.PathEscape(id)+"/kill", q, nil, nil)
}

func (r *restClient) containerRemove(ctx context.Context, id string, force, removeVolumes bool) error {
	q := url.Values{}
	if force {
		q.Set("force", "true")
	}
	if removeVolumes {
		q.Set("v", "true")
	}
	return r.doJSON(ctx, http.MethodDelete, "/"+defaultAPIVersion+"/containers/"+url.PathEscape(id), q, nil, nil)
}

func (r *restClient) containerWait(ctx context.Context, id string) (int64, error) {
	q := url.Values{}
	q.Set("condition", "not-running")
	var resp struct {
		StatusCode int64 `json:"StatusCode"`
		Error      *struct {
			Message string `json:"Message"`
		} `json:"Error"`
	}
	if err := r.doJSON(ctx, http.MethodPost, "/"+defaultAPIVersion+"/containers/"+url.PathEscape(id)+"/wait", q, nil, &resp); err != nil {
		return -1, err
	}
	if resp.Error != nil && resp.Error.Message != "" {
		return resp.StatusCode, errors.New(resp.Error.Message)
	}
	return resp.StatusCode, nil
}

func (r *restClient) containerLogs(ctx context.Context, id string, showStdout, showStderr, timestamps bool, tail string) (io.ReadCloser, error) {
	q := url.Values{}
	if showStdout {
		q.Set("stdout", "1")
	}
	if showStderr {
		q.Set("stderr", "1")
	}
	if timestamps {
		q.Set("timestamps", "1")
	}
	if tail != "" {
		q.Set("tail", tail)
	}
	resp, err := r.doRaw(ctx, http.MethodGet, "/"+defaultAPIVersion+"/containers/"+url.PathEscape(id)+"/logs", q, nil, "")
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 400 {
		defer resp.Body.Close()
		return nil, parseAPIError(resp)
	}
	return resp.Body, nil
}

func (r *restClient) containerStats(ctx context.Context, id string) (*containerStatsResponse, error) {
	q := url.Values{}
	q.Set("stream", "false")
	var stats containerStatsResponse
	if err := r.doJSON(ctx, http.MethodGet, "/"+defaultAPIVersion+"/containers/"+url.PathEscape(id)+"/stats", q, nil, &stats); err != nil {
		return nil, err
	}
	return &stats, nil
}

// demuxStdCopy demultiplexes a Docker Engine 8-byte framed log stream into stdout and stderr writers.
func demuxStdCopy(dstStdout, dstStderr io.Writer, src io.Reader) (int64, error) {
	var (
		hdr   [8]byte
		total int64
	)
	for {
		_, err := io.ReadFull(src, hdr[:])
		if err == io.EOF {
			return total, nil
		}
		if err != nil {
			return total, err
		}
		frameSize := int64(binary.BigEndian.Uint32(hdr[4:8]))
		if frameSize == 0 {
			continue
		}
		var dst io.Writer
		switch hdr[0] {
		case 1:
			dst = dstStdout
		case 2, 3:
			dst = dstStderr
		default:
			dst = io.Discard
		}
		if dst == nil {
			dst = io.Discard
		}
		n, err := io.CopyN(dst, src, frameSize)
		total += n
		if err != nil {
			return total, err
		}
	}
}
