// Command agent-runtime is the Weftplane A2A-contract agent runtime (§5.8).
// It loads the adapter-rendered config, serves the A2A v0.3.0 JSON-RPC
// surface, and takes all egress through the Gateway — fail-closed when no
// lease is present. It reads no Kubernetes API and no Secrets.
package main

import (
	"flag"
	"log"
	"net/http"
	"time"

	"github.com/weftplane/weftplane-operator/internal/agentruntime"
)

func main() {
	config := flag.String("config", "/cfg/config.json", "path to the rendered agent config")
	bundle := flag.String("bundle", "/bundle", "bundle payload root")
	addr := flag.String("addr", ":8080", "A2A listen address")
	flag.Parse()

	cfg, err := agentruntime.Load(*config, *bundle)
	if err != nil {
		// Named startup refusal (§5.8): exit non-zero rather than serve a
		// degraded surface.
		log.Fatal(err)
	}
	srv := &http.Server{
		Addr:              *addr,
		Handler:           agentruntime.New(cfg),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	log.Printf("agent-runtime %s serving A2A v%s on %s", agentruntime.RuntimeVersion, agentruntime.ProtocolVersion, *addr)
	if err := srv.ListenAndServe(); err != nil {
		log.Fatal(err)
	}
}
