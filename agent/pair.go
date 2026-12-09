package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// `realagent pair`: links this computer to a host's account without an admin token (Phase 2).
// The agent asks the platform for a code and shows it; the host types the code at real.cloud/app
// ("My phones" → "Connect a computer"); the agent receives the token once and writes it to the file.
//
//	realagent pair [-platform https://api.real.cloud] [-token-file state/platform.token]

func pairCLI(args []string) int {
	fs := flag.NewFlagSet("pair", flag.ExitOnError)
	base := fs.String("platform", "https://api.real.cloud", "endereço da plataforma")
	tokenFile := fs.String("token-file", "state/platform.token", "onde gravar o token do agente")
	fs.Parse(args)
	if _, err := os.Stat(*tokenFile); err == nil {
		fmt.Fprintf(os.Stderr, "já existe um token em %s: este computador já está conectado (apague o arquivo para conectar a outra conta)\n", *tokenFile)
		return 1
	}
	host, _ := os.Hostname()
	token, agentID, err := pairWithCode(strings.TrimRight(*base, "/"), host, func(code string, expires time.Time) {
		fmt.Printf("\n  Código para conectar este computador: %s %s\n\n", code[:3], code[3:])
		fmt.Printf("  Abra real.cloud/app → Meus celulares → Conectar um computador e digite o código.\n")
		fmt.Printf("  Vale até %s.\n\n", expires.Format("15:04"))
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, "pareamento:", err)
		return 1
	}
	if err := os.MkdirAll(filepath.Dir(*tokenFile), 0o700); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if err := os.WriteFile(*tokenFile, []byte(token+"\n"), 0o600); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	fmt.Printf("Conectado (%s). Token gravado em %s.\nAgora rode: realagent -platform-url %s/v1/agent/connect -platform-token-file %s\n",
		agentID, *tokenFile, strings.Replace(strings.TrimRight(*base, "/"), "https://", "wss://", 1), *tokenFile)
	return 0
}

// pairWithCode requests the code, calls show and waits for the host to confirm; returns the agent token.
func pairWithCode(base, hostname string, show func(code string, expires time.Time)) (token, agentID string, err error) {
	post := func(path string, body any, out any) (int, error) {
		b, _ := json.Marshal(body)
		req, _ := http.NewRequest("POST", base+path, bytes.NewReader(b))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("User-Agent", "realagent/"+agentVersion)
		res, err := (&http.Client{Timeout: 20 * time.Second}).Do(req)
		if err != nil {
			return 0, err
		}
		defer res.Body.Close()
		return res.StatusCode, json.NewDecoder(res.Body).Decode(out)
	}
	var start struct {
		ID         string `json:"id"`
		Code       string `json:"code"`
		PollSecret string `json:"poll_secret"`
		ExpiresAt  int64  `json:"expires_at"`
		Error      string `json:"error"`
	}
	if status, err := post("/v1/agent/pair", map[string]string{"hostname": hostname}, &start); err != nil || status != 201 {
		if err == nil {
			err = errors.New(start.Error)
		}
		return "", "", fmt.Errorf("pedir o código: %w", err)
	}
	show(start.Code, time.UnixMilli(start.ExpiresAt))
	for time.Now().Before(time.UnixMilli(start.ExpiresAt).Add(5 * time.Second)) {
		time.Sleep(3 * time.Second)
		var poll struct {
			Status  string `json:"status"`
			Token   string `json:"token"`
			AgentID string `json:"agent_id"`
			Error   string `json:"error"`
		}
		status, err := post("/v1/agent/pair/"+start.ID, map[string]string{"poll_secret": start.PollSecret}, &poll)
		if err != nil {
			continue // network hiccup: try again
		}
		if status == 200 && poll.Status == "paired" && strings.HasPrefix(poll.Token, "rch_") {
			return poll.Token, poll.AgentID, nil
		}
		if status >= 400 {
			return "", "", errors.New(poll.Error)
		}
	}
	return "", "", errors.New("o código expirou: rode de novo")
}
