// The offline smoke test runs this fixture in the gateway's Docker network namespace.
package main

import (
	"bytes"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"slices"
	"time"
)

const (
	protocolVersion = "2026-07-28"
	issuer          = "https://idp.example.test/realms/it-support"
)

func main() {
	switch {
	case len(os.Args) == 2 && os.Args[1] == "serve":
		for _, backend := range []struct{ port, tool string }{{"18081", "search"}, {"18082", "escalate"}} {
			listener, err := net.Listen("tcp", "127.0.0.1:"+backend.port)
			if err != nil {
				log.Fatal(err)
			}
			server := &http.Server{Handler: toolServer(backend.tool), ReadHeaderTimeout: 2 * time.Second}
			go func() { log.Fatal(server.Serve(listener)) }()
		}
		select {}
	case len(os.Args) == 3 && os.Args[1] == "probe":
		if err := probe(os.Args[2]); err != nil {
			log.Fatal(err)
		}
	default:
		log.Fatal("usage: mcp-fixture serve | probe AUDIENCE")
	}
}

func toolServer(tool string) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /mcp", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" || r.Header.Get("X-Tool-Call-Key") != "" {
			http.Error(w, "caller or tool-call credential sent to shared discovery", http.StatusUnauthorized)
			return
		}
		var call struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		if err := json.NewDecoder(r.Body).Decode(&call); err != nil || call.Method != "tools/list" {
			http.Error(w, "expected tools/list", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"jsonrpc": "2.0", "id": call.ID,
			"result": map[string]any{
				"cacheScope": "private", "resultType": "complete", "ttlMs": 30000,
				"tools": []map[string]any{{"name": tool, "inputSchema": map[string]string{"type": "object"}}},
			},
		})
	})
	return mux
}

func probe(audience string) error {
	token, err := fixtureToken(audience)
	if err != nil {
		return err
	}
	const body = `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientInfo":{"name":"prototype","version":"1"},"io.modelcontextprotocol/clientCapabilities":{}}}}`
	req, err := http.NewRequest(http.MethodPost, "http://127.0.0.1:8080/mcp", bytes.NewBufferString(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Mcp-Protocol-Version", protocolVersion)
	req.Header.Set("Mcp-Method", "tools/list")
	req.Header.Set("Authorization", "Bearer "+token)
	client := http.Client{Timeout: 8 * time.Second}
	res, err := client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	data, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil {
		return err
	}
	var listed struct {
		Result struct {
			Tools []struct{ Name string } `json:"tools"`
		} `json:"result"`
	}
	if res.StatusCode != http.StatusOK || json.Unmarshal(data, &listed) != nil {
		return fmt.Errorf("tools/list returned HTTP %d: %s", res.StatusCode, data)
	}
	names := make([]string, 0, len(listed.Result.Tools))
	for _, tool := range listed.Result.Tools {
		names = append(names, tool.Name)
	}
	slices.Sort(names)
	if !slices.Equal(names, []string{"knowledge_search", "tickets_escalate"}) {
		return fmt.Errorf("unexpected discovered tools: %s", data)
	}
	fmt.Printf("%s: discovered %v\n", audience, names)
	return nil
}

func fixtureToken(audience string) (string, error) {
	data, err := io.ReadAll(os.Stdin)
	if err != nil {
		return "", err
	}
	block, _ := pem.Decode(data)
	if block == nil {
		return "", fmt.Errorf("missing fixture RSA private key")
	}
	var parsed any
	if block.Type == "RSA PRIVATE KEY" {
		parsed, err = x509.ParsePKCS1PrivateKey(block.Bytes)
	} else {
		parsed, err = x509.ParsePKCS8PrivateKey(block.Bytes)
	}
	if err != nil {
		return "", err
	}
	key, ok := parsed.(*rsa.PrivateKey)
	if !ok {
		return "", fmt.Errorf("fixture key must be RSA")
	}
	claims, err := json.Marshal(map[string]any{
		"iss": issuer, "aud": audience, "sub": "prototype-user", "exp": time.Now().Add(time.Minute).Unix(),
	})
	if err != nil {
		return "", err
	}
	enc := base64.RawURLEncoding.EncodeToString
	unsigned := enc([]byte(`{"alg":"RS256","typ":"JWT"}`)) + "." + enc(claims)
	digest := sha256.Sum256([]byte(unsigned))
	signature, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, digest[:])
	if err != nil {
		return "", err
	}
	return unsigned + "." + enc(signature), nil
}
