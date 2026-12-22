package api

import (
	"encoding/json"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"time"

	"cloudiff.local/agents/komodo-agent/internal/state"
)

var (
	reTelemetryPrefix = regexp.MustCompile(`^[a-zA-Z0-9_.-]{1,80}$`)
	reTelemetryURL    = regexp.MustCompile(`^cloudif-p([0-9]+)-d([0-9]+)-web$`)
)

// handleContainerTelemetry ports cloudif_container_telemetry (4853). It keeps
// the exact legacy docker-CLI commands so the JSON shape is identical:
//
//	docker stats --no-stream --format {{json .}}
//	docker ps -a --format {{.Names}}
//	docker inspect <name>
func (s *Server) handleContainerTelemetry(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	prefix := r.URL.Query().Get("prefix")
	if prefix == "" {
		prefix = "cloudif-"
	}
	if !reTelemetryPrefix.MatchString(prefix) {
		writeJSON(w, http.StatusBadRequest, errorEnvelope("invalid_prefix", nil))
		return
	}
	statsRes := s.hostRun(ctx, "docker", []string{"stats", "--no-stream", "--format", "{{json .}}"}, "", 30*time.Second)
	if !statsRes.OK() {
		writeJSON(w, http.StatusBadGateway, errorEnvelope("docker_stats_failed", map[string]any{
			"detail": statsRes.DetailHead(180),
		}))
		return
	}
	stats := map[string]map[string]any{}
	for _, line := range strings.Split(statsRes.Stdout, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var row map[string]any
		if err := json.Unmarshal([]byte(line), &row); err != nil {
			continue
		}
		name := strVal(row["Name"])
		if name == "" {
			name = strVal(row["Container"])
		}
		if name != "" {
			stats[name] = row
		}
	}
	psRes := s.hostRun(ctx, "docker", []string{"ps", "-a", "--format", "{{.Names}}"}, "", 30*time.Second)
	if !psRes.OK() {
		writeJSON(w, http.StatusBadGateway, errorEnvelope("docker_ps_failed", map[string]any{
			"detail": psRes.DetailHead(180),
		}))
		return
	}
	var names []string
	for _, name := range strings.Split(psRes.Stdout, "\n") {
		name = strings.TrimSpace(name)
		if strings.HasPrefix(name, prefix) {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	items := make([]map[string]any, 0, len(names))
	for _, name := range names {
		inspectRes := s.hostRun(ctx, "docker", []string{"inspect", name}, "", 20*time.Second)
		if !inspectRes.OK() {
			continue
		}
		var rows []map[string]any
		if err := json.Unmarshal([]byte(strings.TrimSpace(inspectRes.Stdout)), &rows); err != nil || len(rows) == 0 {
			continue
		}
		info := rows[0]
		stateObj := mapField(info, "State")
		cfg := mapField(info, "Config")
		net := mapField(info, "NetworkSettings")
		health := ""
		if h := mapField(stateObj, "Health"); h != nil {
			health = strVal(h["Status"])
		}
		if health == "" {
			if pyTruthy(stateObj["Running"]) {
				health = "running"
			} else {
				health = "stopped"
			}
		}
		ports := []map[string]any{}
		portsRaw := mapField(net, "Ports")
		portKeys := make([]string, 0, len(portsRaw))
		for key := range portsRaw {
			portKeys = append(portKeys, key)
		}
		sort.Strings(portKeys)
		for _, key := range portKeys {
			vals, _ := portsRaw[key].([]any)
			if len(vals) > 0 {
				for _, rawVal := range vals {
					v, _ := rawVal.(map[string]any)
					ports = append(ports, map[string]any{
						"container": key,
						"host_ip":   strVal(v["HostIp"]),
						"host_port": strVal(v["HostPort"]),
					})
				}
			} else {
				ports = append(ports, map[string]any{"container": key, "host_ip": "", "host_port": ""})
			}
		}
		aliasesSet := map[string]bool{}
		for _, rawNet := range mapField(net, "Networks") {
			nd, _ := rawNet.(map[string]any)
			for _, alias := range listField(nd, "Aliases") {
				if a := strVal(alias); a != "" {
					aliasesSet[a] = true
				}
			}
		}
		aliases := make([]string, 0, len(aliasesSet))
		for a := range aliasesSet {
			aliases = append(aliases, a)
		}
		sort.Strings(aliases)
		st := stats[name]
		if st == nil {
			st = map[string]any{}
		}
		urls := []string{}
		if m := reTelemetryURL.FindStringSubmatch(name); m != nil {
			num, dep := m[1], m[2]
			urls = append(urls, "https://"+num+"-d"+dep+".cloudiff.duckdns.org/")
			if aliasesSet["cloudif-p"+num+"-active-web"] {
				urls = append([]string{"https://" + num + ".cloudiff.duckdns.org/"}, urls...)
			}
		}
		items = append(items, map[string]any{
			"name":           name,
			"image":          strVal(cfg["Image"]),
			"status":         firstNonEmpty(strVal(stateObj["Status"]), "unknown"),
			"health":         health,
			"started_at":     strVal(stateObj["StartedAt"]),
			"finished_at":    strVal(stateObj["FinishedAt"]),
			"cpu":            firstNonEmpty(strVal(st["CPUPerc"]), "0.00%"),
			"memory":         firstNonEmpty(strVal(st["MemUsage"]), "-"),
			"memory_percent": firstNonEmpty(strVal(st["MemPerc"]), "0.00%"),
			"network_io":     firstNonEmpty(strVal(st["NetIO"]), "-"),
			"block_io":       firstNonEmpty(strVal(st["BlockIO"]), "-"),
			"pids":           firstNonEmpty(strVal(st["PIDs"]), "0"),
			"ports":          ports,
			"aliases":        aliases,
			"urls":           urls,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":           true,
		"generated_at": state.Now(),
		"items":        items,
	})
}
