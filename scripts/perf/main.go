package main

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strings"
	"time"
)

var keys [4]string
var client = &http.Client{Timeout: 75 * time.Second}

func check(err error) {
	if err != nil {
		log.Fatal(err)
	}
}

func request(tenant int, method, path string, body, result any) error {
	data, err := json.Marshal(body)
	if err != nil {
		return err
	}
	if body == nil {
		data = nil
	}
	req, err := http.NewRequest(method, "http://127.0.0.1:8080/v1/"+path, bytes.NewReader(data))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+keys[tenant])
	req.Header.Set("Content-Type", "application/json")
	r, err := client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = r.Body.Close() }()
	data, err = io.ReadAll(r.Body)
	if err != nil {
		return err
	}
	if r.StatusCode >= 300 {
		return fmt.Errorf("%s %s returned HTTP %d", method, path, r.StatusCode)
	}
	if result != nil {
		return json.Unmarshal(data, result)
	}
	return nil
}

func setup(tenant int) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	check(err)
	der, err := x509.MarshalPKCS8PrivateKey(key)
	check(err)
	private := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
	check(request(tenant, "POST", "providers", map[string]any{
		"provider": "apns", "environment": "sandbox", "applicationId": fmt.Sprintf("com.test.perf%d", tenant),
		"credentials": map[string]string{"keyId": "ABCDEFGHIJ", "teamId": "ABCDEFGHIJ", "privateKey": string(private)},
	}, nil))
	for _, topic := range []string{"all", "burst", "new"} {
		check(request(tenant, "POST", "topics", map[string]string{"id": topic, "name": topic}, nil))
	}
}

func main() {
	if len(os.Args) < 2 {
		log.Fatal("run with scripts/perf/run.sh")
	}
	for i := 1; i <= 3; i++ {
		key, err := os.ReadFile(fmt.Sprintf("/lab/keys/t%d", i))
		check(err)
		_, s, ok := strings.Cut(string(key), "server_key: ")
		if !ok {
			log.Fatal("missing disposable key")
		}
		keys[i] = strings.TrimSpace(s)
		if os.Args[1] == "setup" {
			setup(i)
		}
	}

	switch os.Args[1] {
	case "setup":
		return
	case "mixed", "fixed", "solo", "full":
		if len(os.Args) != 3 || (os.Args[2] != "required" && os.Args[2] != "independent") {
			log.Fatal("missing or invalid receipt capability")
		}
		run(os.Args[1], os.Args[2] == "required")
	default:
		log.Fatal("unknown scenario")
	}
}
