// funcscan2 mcp — MCP HTTP server for funcscan2 code graphs.
//
// Usage:
//
//	go run ./cmd/mcp --graph graph.json [--host 127.0.0.1] [--port 8765] [--path /mcp]
//
// Or build a binary:
//
//	go build -o funcscan2mcp ./cmd/mcp
//
// Add to Claude Desktop's mcp_servers (claude_desktop_config.json):
//
//	"funcscan2": {
//	  "type": "http",
//	  "url": "http://127.0.0.1:8765/mcp"
//	}
package main

import (
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/notrobot1/funcscan2/mcp"
)

func main() {
	var (
		graphPath = flag.String("graph", "graph.json", "Path to graph.json produced by funcscan2")
		host      = flag.String("host", "127.0.0.1", "Listen host")
		port      = flag.Int("port", 8765, "Listen port")
		mcpPath   = flag.String("path", "/mcp", "HTTP mount path for the MCP endpoint")
	)
	flag.Usage = func() {
		fmt.Fprintf(os.Stderr, "funcscan2 mcp — MCP HTTP server for code graphs\n\n")
		fmt.Fprintf(os.Stderr, "Usage: funcscan2mcp [flags]\n\n")
		flag.PrintDefaults()
		fmt.Fprintf(os.Stderr, `
MCP client config (claude_desktop_config.json):
  "funcscan2": {
    "type": "http",
    "url": "http://127.0.0.1:8765/mcp"
  }
`)
	}
	flag.Parse()

	absGraph, err := filepath.Abs(*graphPath)
	if err != nil {
		log.Fatalf("resolve graph path: %v", err)
	}

	log.Printf("loading graph: %s", absGraph)
	g, err := mcp.LoadGraph(absGraph)
	if err != nil {
		log.Fatalf("load graph: %v", err)
	}
	log.Printf("graph loaded: %d nodes, %d edges", len(g.Nodes), len(g.Edges))

	handler := mcp.NewMCPHandler(g)

	mux := http.NewServeMux()
	mux.Handle(*mcpPath, handler)
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		fmt.Fprintf(w, "funcscan2-mcp  graph=%s  nodes=%d edges=%d\nMCP endpoint: %s\n",
			absGraph, len(g.Nodes), len(g.Edges), *mcpPath)
	})

	addr := fmt.Sprintf("%s:%d", *host, *port)
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		log.Fatalf("listen %s: %v", addr, err)
	}

	srv := &http.Server{
		Handler:      mux,
		ReadTimeout:  30 * time.Second,
		WriteTimeout: 120 * time.Second,
		IdleTimeout:  120 * time.Second,
	}

	go func() {
		ch := make(chan os.Signal, 1)
		signal.Notify(ch, syscall.SIGINT, syscall.SIGTERM)
		<-ch
		log.Println("shutting down…")
		_ = srv.Close()
	}()

	displayHost := *host
	if displayHost == "0.0.0.0" {
		displayHost = "localhost"
	}
	log.Printf("funcscan2-mcp listening on http://%s:%d%s", displayHost, *port, *mcpPath)
	log.Printf("add to MCP client:  { \"type\": \"http\", \"url\": \"http://%s:%d%s\" }",
		displayHost, *port, *mcpPath)

	if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
		log.Fatalf("serve: %v", err)
	}
}
