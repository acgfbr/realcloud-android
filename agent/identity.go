package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"
)

// Identidade da sessão: o que um app dentro do perfil enxerga como "este aparelho". Cada sessão
// tem um perfil de trabalho novo, então o Android ID (base de que cada app deriva o seu, por chave
// de assinatura) é novo a cada sessão e diferente do lado do host. Fica na auditoria para provar.
//
// O que NÃO muda entre sessões (é do hardware): modelo, impressão digital do sistema, serial e
// IMEI. Apps comuns não leem serial nem IMEI desde o Android 10 (precisam de permissão de sistema);
// o MAC que um app vê é aleatório por rede. Registramos o serial só para a auditoria interna.

type SessionIdentity struct {
	ProfileUser   int    `json:"profileUser"`
	AndroidID     string `json:"androidId"`     // do perfil (muda a cada sessão)
	HostAndroidID string `json:"hostAndroidId"` // do usuário 0 (o host); nunca deve coincidir
	Serial        string `json:"serial"`        // hardware; não muda
	Fingerprint   string `json:"fingerprint"`   // sistema; não muda
	Model         string `json:"model"`
	CapturedAt    int64  `json:"capturedAt"`
}

// readIdentity lê os identificadores com o perfil já ligado.
func (r *Registry) readIdentity(ctx context.Context, serial string, user int) *SessionIdentity {
	get := func(cmd string) string {
		out, err := r.adb.Shell(ctx, serial, cmd, 10*time.Second)
		if err != nil {
			return ""
		}
		v := strings.TrimSpace(out)
		if v == "null" {
			return ""
		}
		return v
	}
	return &SessionIdentity{
		ProfileUser:   user,
		AndroidID:     get(fmt.Sprintf("settings get --user %d secure android_id", user)),
		HostAndroidID: get("settings get --user 0 secure android_id"),
		Serial:        get("getprop ro.serialno"),
		Fingerprint:   get("getprop ro.build.fingerprint"),
		Model:         get("getprop ro.product.model"),
		CapturedAt:    time.Now().UnixMilli(),
	}
}

// lastIdentity guarda o Android ID da última sessão de cada celular (para o smoke provar que mudou).
func (s *Store) SaveLastIdentity(serial string, id *SessionIdentity) {
	b, _ := json.Marshal(id)
	os.WriteFile(s.jsonPath("identity", serial), b, 0o600)
}

func (s *Store) LoadLastIdentity(serial string) *SessionIdentity {
	b, err := os.ReadFile(s.jsonPath("identity", serial))
	if err != nil {
		return nil
	}
	var id SessionIdentity
	if json.Unmarshal(b, &id) != nil {
		return nil
	}
	return &id
}
