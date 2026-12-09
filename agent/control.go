package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"time"
)

// Heartbeat to the control server (control/). Every 10 s the agent sends the state of the
// devices; the server is the source of truth for sessions. If the agent goes offline (host's
// computer turned off, no internet), the server ends its sessions; when the agent comes back, the
// reply carries endSessions and the agent ends and cleans up. Without -control-url, none of this runs.

type heartbeatResp struct {
	OK          bool     `json:"ok"`
	EndSessions []string `json:"endSessions"`
}

func (r *Registry) RunHeartbeat(ctx context.Context, url, agentID, token string) {
	client := &http.Client{Timeout: 8 * time.Second}
	tick := time.NewTicker(10 * time.Second)
	defer tick.Stop()
	failing := false
	for {
		err := r.heartbeat(ctx, client, url, agentID, token)
		switch {
		case err != nil && !failing:
			log.Printf("servidor de controle inacessível: %v", err)
			failing = true
		case err == nil && failing:
			log.Printf("servidor de controle de volta")
			failing = false
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func (r *Registry) heartbeat(ctx context.Context, client *http.Client, url, agentID, token string) error {
	body, _ := json.Marshal(map[string]any{"agentId": agentID, "devices": r.Snapshot()})
	req, err := http.NewRequestWithContext(ctx, "POST", url+"/api/heartbeat", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	var hr heartbeatResp
	if err := json.NewDecoder(resp.Body).Decode(&hr); err != nil {
		return err
	}
	for _, id := range hr.EndSessions {
		for _, d := range r.Snapshot() {
			if d.Session != nil && d.Session.ID == id {
				log.Printf("%s: servidor encerrou a sessão %s", d.Serial, id)
				r.endSession(d.Serial, id, "server")
			}
		}
	}
	return nil
}
