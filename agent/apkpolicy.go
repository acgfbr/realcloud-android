package main

import (
	"errors"
	"fmt"
	"slices"
	"strings"
)

/*
Checagem estática do APK de quem aluga, antes de instalar (1ª camada; a 2ª é o travamento em
tempo de execução, apklockdown.go).

As regras do host prometem que quem aluga nunca liga, nunca manda SMS, nunca instala outros apps,
nunca muda configurações e nunca abre os arquivos do host. O perfil de trabalho isola dados e
contas, mas NÃO isola o chip nem a rede: um app do perfil com SEND_SMS e o "Permitir" tocado lá
dentro manda SMS pelo chip do host. Por isso o APK é recusado, com a lista do que pediu, quando
declara qualquer item abaixo. A lista é de nomes exatos (o Android também compara nomes exatos).

Fica de fora de propósito (comum em apps normais e sem risco para o host dentro do perfil):
QUERY_ALL_PACKAGES (só enxerga os apps do perfil), INTERNET, CAMERA, RECORD_AUDIO, localização,
contatos/agenda (os do perfil, vazios), POST_NOTIFICATIONS, FOREGROUND_SERVICE, SYSTEM_ALERT_WINDOW
e READ_PHONE_STATE (estes dois são comuns, então não recusam: são travados em tempo de execução,
apklockdown.go).
*/

// apkDeniedPermissions: <uses-permission> que recusam o APK, com a categoria (vai para a
// mensagem de quem aluga e para a auditoria).
var apkDeniedPermissions = map[string]string{
	// SMS e MMS pelo chip do host (custam dinheiro, recebem códigos de verificação do host)
	"android.permission.SEND_SMS":                   "sms",
	"android.permission.RECEIVE_SMS":                "sms",
	"android.permission.READ_SMS":                   "sms",
	"android.permission.WRITE_SMS":                  "sms", // antiga, mas ainda tem app op
	"android.permission.RECEIVE_MMS":                "sms",
	"android.permission.RECEIVE_WAP_PUSH":           "sms",
	"android.permission.BROADCAST_SMS":              "sms",
	"android.permission.BROADCAST_WAP_PUSH":         "sms",
	"android.permission.SMS_FINANCIAL_TRANSACTIONS": "sms",
	"android.permission.SEND_RESPOND_VIA_MESSAGE":   "sms",
	// ligações pelo chip do host, registro de chamadas e caixa postal
	"android.permission.CALL_PHONE":                      "calls",
	"android.permission.CALL_PRIVILEGED":                 "calls",
	"android.permission.ANSWER_PHONE_CALLS":              "calls",
	"android.permission.PROCESS_OUTGOING_CALLS":          "calls",
	"android.permission.READ_CALL_LOG":                   "calls",
	"android.permission.WRITE_CALL_LOG":                  "calls",
	"android.permission.MANAGE_OWN_CALLS":                "calls",
	"android.permission.USE_SIP":                         "calls",
	"android.permission.ACCEPT_HANDOVER":                 "calls",
	"android.permission.MODIFY_PHONE_STATE":              "calls",
	"com.android.voicemail.permission.ADD_VOICEMAIL":     "calls",
	"com.android.voicemail.permission.READ_VOICEMAIL":    "calls",
	"com.android.voicemail.permission.WRITE_VOICEMAIL":   "calls",
	"android.permission.BIND_INCALL_SERVICE":             "calls",
	"android.permission.BIND_SCREENING_SERVICE":          "calls",
	"android.permission.BIND_CALL_REDIRECTION_SERVICE":   "calls",
	"android.permission.BIND_TELECOM_CONNECTION_SERVICE": "calls",
	// número e identidade do chip do host
	"android.permission.READ_PHONE_NUMBERS":          "phone_number",
	"android.permission.READ_PRIVILEGED_PHONE_STATE": "phone_number",
	// instalar e apagar apps (a promessa é: só o APK que passou por aqui)
	"android.permission.REQUEST_INSTALL_PACKAGES":            "install",
	"android.permission.INSTALL_PACKAGES":                    "install",
	"android.permission.DELETE_PACKAGES":                     "install",
	"android.permission.REQUEST_DELETE_PACKAGES":             "install",
	"android.permission.UPDATE_PACKAGES_WITHOUT_USER_ACTION": "install",
	"android.permission.INSTALL_SELF_UPDATES":                "install",
	// configurações do aparelho
	"android.permission.WRITE_SECURE_SETTINGS": "settings",
	"android.permission.WRITE_SETTINGS":        "settings",
	"android.permission.CHANGE_CONFIGURATION":  "settings",
	"android.permission.MANAGE_DEVICE_ADMINS":  "device_admin",
	// todos os arquivos (no perfil são só os de quem aluga, mas o acesso amplo não tem motivo aqui)
	"android.permission.MANAGE_EXTERNAL_STORAGE": "files",
}

// apkDeniedComponentPermissions: android:permission de service/receiver/activity (ou do
// <application>, que vale para todos) que faz do app um serviço do sistema: acessibilidade (lê e
// toca em tudo), administrador do aparelho, VPN (todo o tráfego), leitor de notificações, teclado
// (tudo o que é digitado), telefone/SMS padrão e serviços da operadora.
var apkDeniedComponentPermissions = map[string]string{
	"android.permission.BIND_ACCESSIBILITY_SERVICE":            "accessibility",
	"android.permission.BIND_DEVICE_ADMIN":                     "device_admin",
	"android.permission.BIND_VPN_SERVICE":                      "vpn",
	"android.permission.BIND_NOTIFICATION_LISTENER_SERVICE":    "notification_listener",
	"android.permission.BIND_NOTIFICATION_ASSISTANT_SERVICE":   "notification_listener",
	"android.permission.BIND_INPUT_METHOD":                     "input_method",
	"android.permission.BIND_INCALL_SERVICE":                   "calls",
	"android.permission.BIND_SCREENING_SERVICE":                "calls",
	"android.permission.BIND_CALL_REDIRECTION_SERVICE":         "calls",
	"android.permission.BIND_TELECOM_CONNECTION_SERVICE":       "calls",
	"android.permission.BIND_VISUAL_VOICEMAIL_SERVICE":         "calls",
	"android.permission.BROADCAST_SMS":                         "sms",
	"android.permission.BROADCAST_WAP_PUSH":                    "sms",
	"android.permission.SEND_RESPOND_VIA_MESSAGE":              "sms",
	"android.permission.BIND_CARRIER_SERVICES":                 "sms",
	"android.permission.BIND_CARRIER_MESSAGING_SERVICE":        "sms",
	"android.permission.BIND_CARRIER_MESSAGING_CLIENT_SERVICE": "sms",
}

// apkMinTargetSdk: app com targetSdkVersion < 23 (Android 5 ou antes) recebe todas as permissões
// perigosas que pede já na instalação, sem pergunta (modelo antigo). Recusado. O Android 14+ já
// recusa instalar esses apps; no 12 e no 13 quem recusa é o agente.
const apkMinTargetSdk = 23

// ApkDeniedItem: um motivo de recusa (item técnico + categoria).
type ApkDeniedItem struct {
	Item     string `json:"item"`
	Category string `json:"category"`
}

// ApkRefusedError: APK recusado pela checagem estática ou pelo travamento. Code é o código estável
// da API (apk_permissions, apk_split, apk_lockdown).
type ApkRefusedError struct {
	Code  string
	Items []ApkDeniedItem
	Note  string
}

var (
	ErrApkPermissions = errors.New("o APK pede o que nunca é liberado num celular alugado")
	ErrApkSplit       = errors.New("APK dividido (split) não pode ser conferido inteiro")
	ErrApkLockdown    = errors.New("o celular não conseguiu travar as permissões do app; ele foi removido")
)

func (e *ApkRefusedError) sentinel() error {
	switch e.Code {
	case "apk_split":
		return ErrApkSplit
	case "apk_lockdown":
		return ErrApkLockdown
	}
	return ErrApkPermissions
}

func (e *ApkRefusedError) Error() string {
	var b strings.Builder
	b.WriteString(e.sentinel().Error())
	if len(e.Items) > 0 {
		b.WriteString(": ")
		b.WriteString(strings.Join(deniedNames(e.Items), ", "))
	}
	if e.Note != "" {
		b.WriteString(" (" + e.Note + ")")
	}
	return b.String()
}

func (e *ApkRefusedError) Is(t error) bool { return t == e.sentinel() }

func deniedNames(items []ApkDeniedItem) []string {
	out := make([]string, len(items))
	for i, it := range items {
		out[i] = it.Item
	}
	return out
}

// shortPerm: "android.permission.SEND_SMS" → "SEND_SMS" (as outras ficam inteiras).
func shortPerm(p string) string { return strings.TrimPrefix(p, "android.permission.") }

// apkViolations: tudo o que recusa o APK na checagem estática (lista vazia = pode instalar).
// Split vem separado: ele muda o código do erro.
func apkViolations(m apkMeta) (perms, split []ApkDeniedItem) {
	seen := map[string]bool{}
	add := func(list *[]ApkDeniedItem, item, cat string) {
		if !seen[item] {
			seen[item] = true
			*list = append(*list, ApkDeniedItem{Item: item, Category: cat})
		}
	}
	for _, p := range m.Permissions {
		if cat, ok := apkDeniedPermissions[p]; ok {
			add(&perms, shortPerm(p), cat)
		}
	}
	for _, p := range m.AppPermissions {
		if cat, ok := apkDeniedComponentPermissions[p]; ok {
			add(&perms, shortPerm(p)+" (application)", cat)
		}
	}
	for _, c := range m.Components {
		if cat, ok := apkDeniedComponentPermissions[c.Permission]; ok {
			add(&perms, fmt.Sprintf("%s (%s %s)", shortPerm(c.Permission), c.Kind, c.Name), cat)
		}
	}
	for _, u := range m.Unresolved {
		add(&perms, u+" → recurso", "unresolved")
	}
	target := m.TargetSdk
	if target == 0 {
		target = max(m.MinSdk, 1) // sem targetSdkVersion, o Android usa o minSdkVersion
	}
	if target < apkMinTargetSdk {
		add(&perms, fmt.Sprintf("targetSdkVersion %d", target), "legacy_target")
	}
	if m.Split != "" {
		add(&split, "split="+m.Split, "split")
	}
	if m.FeatureSplit {
		add(&split, "isFeatureSplit", "split")
	}
	if m.SplitRequired {
		add(&split, "isSplitRequired", "split")
	}
	if m.RequiredSplitTypes != "" {
		add(&split, "requiredSplitTypes="+m.RequiredSplitTypes, "split")
	}
	if m.UsesSplit {
		add(&split, "uses-split", "split")
	}
	return perms, split
}

// checkApkStatic: erro *ApkRefusedError se o APK não pode entrar.
func checkApkStatic(m apkMeta) error {
	perms, split := apkViolations(m)
	if len(split) > 0 {
		return &ApkRefusedError{Code: "apk_split", Items: split}
	}
	if len(perms) > 0 {
		return &ApkRefusedError{Code: "apk_permissions", Items: perms}
	}
	return nil
}

// apkLockPermissions: permissões que, se o Android disser que o app pede, são revogadas e
// travadas em tempo de execução. Inclui READ_PHONE_STATE (comum, não recusa o APK; com ela um app
// com targetSdk ≤ 29 lê o número do chip do host).
func apkLockPermissions() []string {
	out := []string{"android.permission.READ_PHONE_STATE"}
	for p := range apkDeniedPermissions {
		out = append(out, p)
	}
	slices.Sort(out)
	return out
}
