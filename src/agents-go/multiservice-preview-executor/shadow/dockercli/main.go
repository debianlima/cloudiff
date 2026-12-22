// Command dockercli is a drop-in `docker.exe` shim used only by the shadow
// harness. The Python reference executor shells out to the docker CLI; this
// shim forwards argv to the fake engine's /__cli endpoint so the reference can
// run unmodified, without a real Docker daemon and without secrets.
package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"time"
)

type cliResponse struct {
	Stdout string `json:"stdout"`
	Stderr string `json:"stderr"`
	Exit   int    `json:"exit"`
}

func main() {
	base := os.Getenv("CLOUDIF_SHADOW_ENGINE_URL")
	if base == "" {
		fmt.Fprintln(os.Stderr, "docker(shim): CLOUDIF_SHADOW_ENGINE_URL is not set")
		os.Exit(127)
	}
	payload, err := json.Marshal(map[string]any{"argv": os.Args[1:]})
	if err != nil {
		fmt.Fprintln(os.Stderr, "docker(shim): encode argv:", err)
		os.Exit(127)
	}
	client := &http.Client{Timeout: 120 * time.Second}
	response, err := client.Post(base+"/__cli", "application/json", bytes.NewReader(payload))
	if err != nil {
		fmt.Fprintln(os.Stderr, "docker(shim): engine unreachable:", err)
		os.Exit(125)
	}
	defer response.Body.Close()
	var out cliResponse
	if err := json.NewDecoder(response.Body).Decode(&out); err != nil {
		fmt.Fprintln(os.Stderr, "docker(shim): decode response:", err)
		os.Exit(125)
	}
	if out.Stdout != "" {
		fmt.Fprint(os.Stdout, out.Stdout)
	}
	if out.Stderr != "" {
		fmt.Fprint(os.Stderr, out.Stderr)
	}
	os.Exit(out.Exit)
}
