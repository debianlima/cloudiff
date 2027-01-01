// Command shadowengine is a fake Docker Engine used only by the shadow
// harness. It speaks the subset of the Engine HTTP API the Go executor uses
// and, through /__cli, the subset of the docker CLI the Python reference
// shells out to. Containers are simulated by in-process HTTP servers bound to
// 127.0.0.1, so both executors can really create, probe, proxy and remove
// them without a daemon, without images and without secrets.
//
// It is test scaffolding: it never talks to a real Docker socket and never
// publishes anything but loopback ephemeral ports.
package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

type image struct {
	ID     string            `json:"id"`
	User   string            `json:"user"`
	Labels map[string]string `json:"labels"`
}

type network struct {
	Name     string            `json:"name"`
	Driver   string            `json:"driver"`
	Internal bool              `json:"internal"`
	Labels   map[string]string `json:"labels"`
}

type container struct {
	Name          string            `json:"name"`
	ID            string            `json:"id"`
	Image         string            `json:"image"`
	Labels        map[string]string `json:"labels"`
	Network       string            `json:"network"`
	Alias         string            `json:"alias"`
	ContainerPort int               `json:"container_port"`
	ExposedPorts  []string          `json:"exposed_ports"`
	HostIP        string            `json:"host_ip"`
	HostPort      int               `json:"host_port"`
	ReadOnly      bool              `json:"read_only"`
	CapDrop       []string          `json:"cap_drop"`
	SecurityOpt   []string          `json:"security_opt"`
	PidsLimit     int64             `json:"pids_limit"`
	Memory        int64             `json:"memory"`
	NanoCPUs      int64             `json:"nano_cpus"`
	Restart       string            `json:"restart"`
	Tmpfs         map[string]string `json:"tmpfs"`
	Running       bool              `json:"running"`

	server *http.Server
}

type engine struct {
	mu         sync.Mutex
	images     map[string]image
	networks   map[string]*network
	containers map[string]*container
	fail       map[string]string
}

func newEngine() *engine {
	return &engine{
		images:     map[string]image{},
		networks:   map[string]*network{},
		containers: map[string]*container{},
		fail:       map[string]string{},
	}
}

func containerID(name string) string {
	sum := sha256.Sum256([]byte("shadow-container:" + name))
	return hex.EncodeToString(sum[:])
}

func main() {
	addr := flag.String("addr", "127.0.0.1:0", "listen address")
	seed := flag.String("seed", "", "path to a seed JSON file with images")
	flag.Parse()

	eng := newEngine()
	if *seed != "" {
		if err := eng.loadSeed(*seed); err != nil {
			log.Fatalf("shadowengine: seed: %v", err)
		}
	}
	mux := http.NewServeMux()
	eng.routes(mux)
	listener, err := net.Listen("tcp", *addr)
	if err != nil {
		log.Fatalf("shadowengine: listen: %v", err)
	}
	fmt.Printf("SHADOW_ENGINE_READY %s\n", listener.Addr().String())
	os.Stdout.Sync()
	server := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	if err := server.Serve(listener); err != nil && err != http.ErrServerClosed {
		log.Fatalf("shadowengine: serve: %v", err)
	}
}

func (e *engine) loadSeed(path string) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var payload struct {
		Images []image `json:"images"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return err
	}
	for _, item := range payload.Images {
		if item.Labels == nil {
			item.Labels = map[string]string{}
		}
		e.images[item.ID] = item
	}
	return nil
}

func (e *engine) routes(mux *http.ServeMux) {
	mux.HandleFunc("/_ping", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("API-Version", "1.51")
		w.Header().Set("Content-Type", "text/plain")
		fmt.Fprint(w, "OK")
	})
	mux.HandleFunc("/__seed", e.handleSeed)
	mux.HandleFunc("/__state", e.handleState)
	mux.HandleFunc("/__cli", e.handleCLI)
	mux.HandleFunc("/__fail", e.handleFail)
	mux.HandleFunc("/__kill", e.handleKill)
	mux.HandleFunc("/__reset", e.handleReset)
	mux.HandleFunc("/images/", e.handleImages)
	mux.HandleFunc("/networks/", e.handleNetworks)
	mux.HandleFunc("/containers/", e.handleContainers)
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	raw, err := json.Marshal(value)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(raw)
}

func writeError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]string{"message": message})
}

func (e *engine) handleSeed(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	var payload struct {
		Images []image `json:"images"`
	}
	if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	for _, item := range payload.Images {
		if item.Labels == nil {
			item.Labels = map[string]string{}
		}
		e.images[item.ID] = item
	}
	writeJSON(w, http.StatusOK, map[string]any{"images": len(e.images)})
}

func (e *engine) handleState(w http.ResponseWriter, r *http.Request) {
	e.mu.Lock()
	defer e.mu.Unlock()
	containers := make([]container, 0, len(e.containers))
	names := make([]string, 0, len(e.containers))
	for name := range e.containers {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		item := *e.containers[name]
		item.server = nil
		if item.Labels == nil {
			item.Labels = map[string]string{}
		}
		if item.Tmpfs == nil {
			item.Tmpfs = map[string]string{}
		}
		containers = append(containers, item)
	}
	networks := make([]network, 0, len(e.networks))
	networkNames := make([]string, 0, len(e.networks))
	for name := range e.networks {
		networkNames = append(networkNames, name)
	}
	sort.Strings(networkNames)
	for _, name := range networkNames {
		networks = append(networks, *e.networks[name])
	}
	writeJSON(w, http.StatusOK, map[string]any{"containers": containers, "networks": networks})
}

func (e *engine) handleFail(w http.ResponseWriter, r *http.Request) {
	e.mu.Lock()
	defer e.mu.Unlock()
	var payload struct {
		Op      string `json:"op"`
		Message string `json:"message"`
	}
	if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if payload.Op == "" {
		writeError(w, http.StatusBadRequest, "op is required")
		return
	}
	if payload.Message == "" {
		delete(e.fail, payload.Op)
	} else {
		e.fail[payload.Op] = payload.Message
	}
	writeJSON(w, http.StatusOK, map[string]any{"fail": e.fail})
}

func (e *engine) handleKill(w http.ResponseWriter, r *http.Request) {
	e.mu.Lock()
	name := r.URL.Query().Get("name")
	item, ok := e.containers[name]
	if ok {
		e.stopLocked(item)
	}
	e.mu.Unlock()
	if !ok {
		writeError(w, http.StatusNotFound, "no such container: "+name)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"name": name, "running": false})
}

func (e *engine) handleReset(w http.ResponseWriter, r *http.Request) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, item := range e.containers {
		e.stopLocked(item)
	}
	e.containers = map[string]*container{}
	e.networks = map[string]*network{}
	e.fail = map[string]string{}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (e *engine) handleImages(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	ref := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/images/"), "/json")
	e.mu.Lock()
	item, ok := e.images[ref]
	e.mu.Unlock()
	if !ok {
		writeError(w, http.StatusNotFound, "No such image: "+ref)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"Id": item.ID,
		"Config": map[string]any{
			"User":   item.User,
			"Labels": item.Labels,
		},
	})
}

func (e *engine) handleNetworks(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimPrefix(r.URL.Path, "/networks/")
	switch {
	case name == "create" && r.Method == http.MethodPost:
		var body struct {
			Name           string            `json:"Name"`
			Driver         string            `json:"Driver"`
			Internal       bool              `json:"Internal"`
			CheckDuplicate bool              `json:"CheckDuplicate"`
			Labels         map[string]string `json:"Labels"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		e.mu.Lock()
		defer e.mu.Unlock()
		if _, exists := e.networks[body.Name]; exists {
			if body.CheckDuplicate {
				writeError(w, http.StatusConflict, "network with name "+body.Name+" already exists")
				return
			}
			writeError(w, http.StatusConflict, "network with name "+body.Name+" already exists")
			return
		}
		driver := body.Driver
		if driver == "" {
			driver = "bridge"
		}
		labels := body.Labels
		if labels == nil {
			labels = map[string]string{}
		}
		e.networks[body.Name] = &network{Name: body.Name, Driver: driver, Internal: body.Internal, Labels: labels}
		writeJSON(w, http.StatusCreated, map[string]any{"Id": containerID("network:" + body.Name), "Warning": ""})
	case r.Method == http.MethodGet:
		e.mu.Lock()
		item, ok := e.networks[name]
		e.mu.Unlock()
		if !ok {
			writeError(w, http.StatusNotFound, "network "+name+" not found")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"Name":     item.Name,
			"Driver":   item.Driver,
			"Internal": item.Internal,
			"Labels":   item.Labels,
		})
	case r.Method == http.MethodDelete:
		e.mu.Lock()
		_, ok := e.networks[name]
		delete(e.networks, name)
		e.mu.Unlock()
		if !ok {
			writeError(w, http.StatusNotFound, "network "+name+" not found")
			return
		}
		w.WriteHeader(http.StatusNoContent)
	default:
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

func (e *engine) handleContainers(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/containers/")
	switch {
	case rest == "json" && r.Method == http.MethodGet:
		all := r.URL.Query().Get("all")
		e.mu.Lock()
		names := make([]string, 0, len(e.containers))
		for name, item := range e.containers {
			if all == "" && !item.Running {
				continue
			}
			names = append(names, name)
		}
		e.mu.Unlock()
		sort.Strings(names)
		out := make([]map[string]any, 0, len(names))
		for _, name := range names {
			out = append(out, map[string]any{
				"Id":    containerID(name),
				"Names": []string{"/" + name},
				"State": "running",
			})
		}
		writeJSON(w, http.StatusOK, out)
	case rest == "create" && r.Method == http.MethodPost:
		e.createContainer(w, r)
	case strings.HasSuffix(rest, "/json") && r.Method == http.MethodGet:
		ref := strings.TrimSuffix(rest, "/json")
		e.mu.Lock()
		item, ok := e.lookupLocked(ref)
		var payload map[string]any
		if ok {
			ports := map[string]any{}
			if item.HostPort > 0 && item.ContainerPort > 0 {
				ports[strconv.Itoa(item.ContainerPort)+"/tcp"] = []map[string]string{{
					"HostIp":   item.HostIP,
					"HostPort": strconv.Itoa(item.HostPort),
				}}
			}
			payload = map[string]any{
				"Id":    item.ID,
				"Name":  "/" + item.Name,
				"State": map[string]any{"Running": item.Running},
				"NetworkSettings": map[string]any{
					"Ports": ports,
				},
			}
		}
		e.mu.Unlock()
		if !ok {
			writeError(w, http.StatusNotFound, "No such container: "+ref)
			return
		}
		writeJSON(w, http.StatusOK, payload)
	case strings.HasSuffix(rest, "/start") && r.Method == http.MethodPost:
		ref := strings.TrimSuffix(rest, "/start")
		e.mu.Lock()
		item, ok := e.lookupLocked(ref)
		var failure string
		if ok {
			failure = e.fail["run"]
			if failure == "" {
				e.startLocked(item)
			}
		}
		e.mu.Unlock()
		if !ok {
			writeError(w, http.StatusNotFound, "No such container: "+ref)
			return
		}
		if failure != "" {
			writeError(w, http.StatusInternalServerError, failure)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodDelete:
		ref := rest
		e.mu.Lock()
		item, ok := e.lookupLocked(ref)
		if ok {
			e.stopLocked(item)
			delete(e.containers, item.Name)
		}
		e.mu.Unlock()
		if !ok {
			writeError(w, http.StatusNotFound, "No such container: "+ref)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	default:
		writeError(w, http.StatusNotFound, "not found")
	}
}

func (e *engine) createContainer(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Image        string            `json:"Image"`
		Labels       map[string]string `json:"Labels"`
		ExposedPorts map[string]any    `json:"ExposedPorts"`
		HostConfig   struct {
			NetworkMode    string            `json:"NetworkMode"`
			ReadonlyRootfs bool              `json:"ReadonlyRootfs"`
			Tmpfs          map[string]string `json:"Tmpfs"`
			CapDrop        []string          `json:"CapDrop"`
			SecurityOpt    []string          `json:"SecurityOpt"`
			PidsLimit      int64             `json:"PidsLimit"`
			Memory         int64             `json:"Memory"`
			NanoCpus       int64             `json:"NanoCpus"`
			PortBindings   map[string][]struct {
				HostIP   string `json:"HostIp"`
				HostPort string `json:"HostPort"`
			} `json:"PortBindings"`
			RestartPolicy struct {
				Name string `json:"Name"`
			} `json:"RestartPolicy"`
		} `json:"HostConfig"`
		NetworkingConfig struct {
			EndpointsConfig map[string]struct {
				Aliases []string `json:"Aliases"`
			} `json:"EndpointsConfig"`
		} `json:"NetworkingConfig"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	name := r.URL.Query().Get("name")
	if name == "" {
		writeError(w, http.StatusBadRequest, "name is required")
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if message := e.fail["run"]; message != "" {
		writeError(w, http.StatusInternalServerError, message)
		return
	}
	if message := e.fail["create"]; message != "" {
		writeError(w, http.StatusInternalServerError, message)
		return
	}
	if _, exists := e.containers[name]; exists {
		writeError(w, http.StatusConflict, "Conflict. The container name \"/"+name+"\" is already in use")
		return
	}
	if _, ok := e.images[body.Image]; !ok {
		writeError(w, http.StatusNotFound, "No such image: "+body.Image)
		return
	}
	item := &container{
		Name:        name,
		ID:          containerID(name),
		Image:       body.Image,
		Labels:      body.Labels,
		Network:     body.HostConfig.NetworkMode,
		ReadOnly:    body.HostConfig.ReadonlyRootfs,
		CapDrop:     body.HostConfig.CapDrop,
		SecurityOpt: body.HostConfig.SecurityOpt,
		PidsLimit:   body.HostConfig.PidsLimit,
		Memory:      body.HostConfig.Memory,
		NanoCPUs:    body.HostConfig.NanoCpus,
		Restart:     body.HostConfig.RestartPolicy.Name,
		Tmpfs:       body.HostConfig.Tmpfs,
	}
	for port := range body.ExposedPorts {
		item.ExposedPorts = append(item.ExposedPorts, port)
		item.ContainerPort = atoi(strings.SplitN(port, "/", 2)[0])
	}
	sort.Strings(item.ExposedPorts)
	for _, bindings := range body.HostConfig.PortBindings {
		for _, binding := range bindings {
			item.HostIP = binding.HostIP
		}
	}
	if endpoints, ok := body.NetworkingConfig.EndpointsConfig[body.HostConfig.NetworkMode]; ok && len(endpoints.Aliases) > 0 {
		item.Alias = endpoints.Aliases[0]
	}
	if item.Labels == nil {
		item.Labels = map[string]string{}
	}
	if item.Tmpfs == nil {
		item.Tmpfs = map[string]string{}
	}
	e.containers[name] = item
	writeJSON(w, http.StatusCreated, map[string]any{"Id": item.ID, "Warnings": []string{}})
}

func (e *engine) lookupLocked(ref string) (*container, bool) {
	if item, ok := e.containers[ref]; ok {
		return item, true
	}
	for _, item := range e.containers {
		if item.ID == ref {
			return item, true
		}
	}
	return nil, false
}

func (e *engine) startLocked(item *container) {
	if item.server != nil {
		_ = item.server.Close()
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return
	}
	item.HostIP = "127.0.0.1"
	item.HostPort = listener.Addr().(*net.TCPAddr).Port
	server := &http.Server{Handler: containerHandler(item.Name), ReadHeaderTimeout: 5 * time.Second}
	item.server = server
	item.Running = true
	go func() { _ = server.Serve(listener) }()
}

func (e *engine) stopLocked(item *container) {
	if item.server != nil {
		_ = item.server.Close()
		item.server = nil
	}
	item.Running = false
}

// containerHandler simulates one application container. Fixed, identical
// behaviour for every service so the two executors face the same upstream.
func containerHandler(name string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Upstream-Only", "must-not-leak")
		w.Header().Set("X-Shadow-Container", name)
		switch r.URL.Path {
		case "/big":
			w.Header().Set("Content-Type", "application/octet-stream")
			w.WriteHeader(http.StatusOK)
			chunk := make([]byte, 64<<10)
			_, _ = w.Write(chunk)
			for i := 0; i < 48; i++ { // 3 MiB
				_, _ = w.Write(chunk)
			}
		case "/redirect":
			w.Header().Set("Location", "/target")
			w.WriteHeader(http.StatusFound)
		case "/cookie":
			w.Header().Set("Set-Cookie", "cloudif-app-session=leak; Path=/")
			w.Header().Set("Cache-Control", "max-age=60")
			w.Header().Set("Content-Type", "text/plain")
			fmt.Fprint(w, "cookie")
		case "/echo":
			body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
			selected := map[string]string{}
			for key, values := range r.Header {
				lower := strings.ToLower(key)
				switch lower {
				case "accept", "accept-language", "content-type", "if-none-match", "range", "user-agent",
					"x-forwarded-prefix", "cookie", "authorization", "x-should-not-arrive":
					selected[lower] = strings.Join(values, ",")
				}
			}
			writeJSON(w, http.StatusOK, map[string]any{
				"service":  name,
				"method":   r.Method,
				"path":     r.URL.Path,
				"query":    r.URL.RawQuery,
				"body":     string(body),
				"headers":  selected,
				"received": len(body),
			})
		default:
			w.Header().Set("Content-Type", "text/plain")
			w.WriteHeader(http.StatusOK)
			fmt.Fprint(w, "ok:"+r.URL.Path)
		}
	})
}

func atoi(value string) int {
	n, err := strconv.Atoi(value)
	if err != nil {
		return 0
	}
	return n
}

func memoryBytes(value string) int64 {
	value = strings.TrimSpace(strings.ToLower(value))
	multiplier := int64(1)
	switch {
	case strings.HasSuffix(value, "g"):
		multiplier = 1 << 30
		value = strings.TrimSuffix(value, "g")
	case strings.HasSuffix(value, "m"):
		multiplier = 1 << 20
		value = strings.TrimSuffix(value, "m")
	case strings.HasSuffix(value, "k"):
		multiplier = 1 << 10
		value = strings.TrimSuffix(value, "k")
	}
	n, err := strconv.ParseFloat(value, 64)
	if err != nil {
		return 0
	}
	return int64(n * float64(multiplier))
}

func nanoCPUs(value string) int64 {
	n, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
	if err != nil {
		return 0
	}
	return int64(n * 1e9)
}

// handleCLI implements the docker CLI surface used by the Python reference.
func (e *engine) handleCLI(w http.ResponseWriter, r *http.Request) {
	var payload struct {
		Argv []string `json:"argv"`
	}
	if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	stdout, stderr, code := e.cli(payload.Argv)
	writeJSON(w, http.StatusOK, map[string]any{"stdout": stdout, "stderr": stderr, "exit": code})
}

func (e *engine) cli(argv []string) (string, string, int) {
	if len(argv) == 0 {
		return "", "docker(shim): empty argv", 125
	}
	switch argv[0] {
	case "image":
		if len(argv) >= 3 && argv[1] == "inspect" {
			return e.cliImageInspect(argv[2])
		}
		return "", "docker(shim): unsupported image command: " + strings.Join(argv, " "), 125
	case "inspect":
		if len(argv) >= 2 {
			return e.cliInspect(argv[len(argv)-1])
		}
		return "", "docker(shim): inspect needs a target", 125
	case "ps":
		all := false
		for _, arg := range argv[1:] {
			if arg == "-a" || arg == "--all" {
				all = true
			}
		}
		return e.cliPS(all), "", 0
	case "rm":
		target := ""
		for _, arg := range argv[1:] {
			if strings.HasPrefix(arg, "-") {
				continue
			}
			target = arg
		}
		e.mu.Lock()
		defer e.mu.Unlock()
		item, ok := e.lookupLocked(target)
		if !ok {
			return "", "Error: No such container: " + target, 1
		}
		e.stopLocked(item)
		delete(e.containers, item.Name)
		return target + "\n", "", 0
	case "network":
		if len(argv) >= 2 && argv[1] == "create" {
			return e.cliNetworkCreate(argv[2:])
		}
		if len(argv) >= 2 && argv[1] == "rm" {
			name := argv[len(argv)-1]
			e.mu.Lock()
			defer e.mu.Unlock()
			if _, ok := e.networks[name]; !ok {
				return "", "Error response from daemon: network " + name + " not found", 1
			}
			delete(e.networks, name)
			return name + "\n", "", 0
		}
		return "", "docker(shim): unsupported network command: " + strings.Join(argv, " "), 125
	case "run":
		return e.cliRun(argv[1:])
	default:
		return "", "docker(shim): unsupported command: " + strings.Join(argv, " "), 125
	}
}

func (e *engine) cliImageInspect(ref string) (string, string, int) {
	e.mu.Lock()
	item, ok := e.images[ref]
	e.mu.Unlock()
	if !ok {
		return "", "Error: No such image: " + ref, 1
	}
	raw, err := json.Marshal([]map[string]any{{
		"Id": item.ID,
		"Config": map[string]any{
			"User":   item.User,
			"Labels": item.Labels,
		},
	}})
	if err != nil {
		return "", err.Error(), 125
	}
	return string(raw) + "\n", "", 0
}

func (e *engine) cliInspect(name string) (string, string, int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	item, ok := e.lookupLocked(name)
	if !ok {
		return "", "Error: No such object: " + name, 1
	}
	ports := map[string]any{}
	if item.HostPort > 0 && item.ContainerPort > 0 {
		ports[strconv.Itoa(item.ContainerPort)+"/tcp"] = []map[string]string{{
			"HostIp":   item.HostIP,
			"HostPort": strconv.Itoa(item.HostPort),
		}}
	}
	raw, err := json.Marshal([]map[string]any{{
		"Id":    item.ID,
		"Name":  "/" + item.Name,
		"State": map[string]any{"Running": item.Running},
		"NetworkSettings": map[string]any{
			"Ports": ports,
		},
	}})
	if err != nil {
		return "", err.Error(), 125
	}
	return string(raw) + "\n", "", 0
}

func (e *engine) cliPS(all bool) string {
	e.mu.Lock()
	defer e.mu.Unlock()
	names := make([]string, 0, len(e.containers))
	for name, item := range e.containers {
		if !all && !item.Running {
			continue
		}
		names = append(names, name)
	}
	sort.Strings(names)
	if len(names) == 0 {
		return ""
	}
	return strings.Join(names, "\n") + "\n"
}

func (e *engine) cliNetworkCreate(args []string) (string, string, int) {
	item := &network{Driver: "bridge", Labels: map[string]string{}}
	for index := 0; index < len(args); index++ {
		arg := args[index]
		switch arg {
		case "--internal":
			item.Internal = true
		case "--label":
			if index+1 < len(args) {
				index++
				key, value, found := strings.Cut(args[index], "=")
				if found {
					item.Labels[key] = value
				}
			}
		case "--driver":
			if index+1 < len(args) {
				index++
				item.Driver = args[index]
			}
		default:
			if strings.HasPrefix(arg, "--") {
				continue
			}
			item.Name = arg
		}
	}
	if item.Name == "" {
		return "", "docker(shim): network create needs a name", 125
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if _, exists := e.networks[item.Name]; exists {
		return "", "Error response from daemon: network with name " + item.Name + " already exists", 1
	}
	e.networks[item.Name] = item
	return item.Name + "\n", "", 0
}

func (e *engine) cliRun(args []string) (string, string, int) {
	item := &container{Labels: map[string]string{}, Tmpfs: map[string]string{}}
	for index := 0; index < len(args); index++ {
		arg := args[index]
		switch arg {
		case "-d", "--detach", "--read-only":
			if arg == "--read-only" {
				item.ReadOnly = true
			}
		case "--name":
			index++
			item.Name = args[index]
		case "--network":
			index++
			item.Network = args[index]
		case "--network-alias":
			index++
			item.Alias = args[index]
		case "--restart":
			index++
			item.Restart = args[index]
		case "--tmpfs":
			index++
			if index < len(args) {
				target, options, found := strings.Cut(args[index], ":")
				if !found {
					target, options = args[index], ""
				}
				item.Tmpfs[target] = options
			}
		case "--cap-drop":
			index++
			item.CapDrop = append(item.CapDrop, args[index])
		case "--security-opt":
			index++
			item.SecurityOpt = append(item.SecurityOpt, args[index])
		case "--pids-limit":
			index++
			item.PidsLimit = int64(atoi(args[index]))
		case "--memory":
			index++
			item.Memory = memoryBytes(args[index])
		case "--cpus":
			index++
			item.NanoCPUs = nanoCPUs(args[index])
		case "-p", "--publish":
			index++
			parts := strings.SplitN(args[index], ":", 3)
			if len(parts) == 3 {
				item.HostIP = parts[0]
				item.ContainerPort = atoi(parts[2])
				item.ExposedPorts = []string{parts[2] + "/tcp"}
			}
		case "--label":
			index++
			key, value, found := strings.Cut(args[index], "=")
			if found {
				item.Labels[key] = value
			}
		default:
			if strings.HasPrefix(arg, "-") {
				continue
			}
			item.Image = arg
		}
	}
	if item.Name == "" || item.Image == "" {
		return "", "docker(shim): run needs --name and an image", 125
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if message := e.fail["run"]; message != "" {
		return "", "Error response from daemon: " + message, 1
	}
	if _, exists := e.containers[item.Name]; exists {
		return "", "Error response from daemon: Conflict. The container name \"/" + item.Name + "\" is already in use", 1
	}
	if _, ok := e.images[item.Image]; !ok {
		return "", "Error response from daemon: No such image: " + item.Image, 1
	}
	item.ID = containerID(item.Name)
	e.containers[item.Name] = item
	e.startLocked(item)
	return item.ID + "\n", "", 0
}
