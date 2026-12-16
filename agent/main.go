// realagent: Real Cloud host agent (POC).
// Discovers the Androids on USB, tracks their health, controls exclusive sessions with
// verified cleanup and streams screen + touch to the browser via scrcpy-server.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
)

type Config struct {
	Addr             string
	AdbBin           string
	ScrcpyServer     string
	StateDir         string
	WebDir           string
	MaxSize          int
	BitRate          int // initial video bitrate; in the WebRTC session it follows the bandwidth (bitrate.go)
	MinBitRate       int
	MaxBitRate       int
	VideoCodecOpts   string // MediaCodec options (scrcpy's video_codec_options)
	MaxFPS           int
	TempNoNewSession float64
	TempCritical     float64
	PricePerMinute   float64
	IdleEnd          time.Duration // a session with no tab connected ends after this
	MaxSession       time.Duration // maximum session duration (0 = no limit)
	SmokeEvery       time.Duration // automatic smoke test while the phone is free (0 = off)
	HostAPK          string
	LostGrace        time.Duration
	WipeAfter        time.Duration
}

func main() {
	attachParentConsole() // Windows: binary without a console, the commands write to the caller's terminal
	if len(os.Args) > 1 && (os.Args[1] == "version" || os.Args[1] == "-version" || os.Args[1] == "--version") {
		fmt.Println(agentVersion)
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "relaunch-helper" {
		os.Exit(relaunchHelperCLI(os.Args[2:]))
	}
	if len(os.Args) > 1 && os.Args[1] == "pair" {
		os.Exit(pairCLI(os.Args[2:]))
	}
	if len(os.Args) > 1 && os.Args[1] == "install" {
		os.Exit(installCLI(os.Args[2:]))
	}
	if len(os.Args) > 1 && os.Args[1] == "uninstall" {
		os.Exit(uninstallCLI(os.Args[2:]))
	}
	if len(os.Args) > 1 && os.Args[1] == "smoke" {
		os.Exit(smokeCLI(os.Args[2:]))
	}
	// `realagent mcp`: personal mode (your own phone with Claude): no platform, no fleet
	// preparation (doesn't touch the lock screen, sound or apps), no router port; only the local MCP and the API
	personal := false
	if len(os.Args) > 1 && os.Args[1] == "mcp" {
		personal = true
		os.Args = append(os.Args[:1], os.Args[2:]...)
	}
	var cfg Config
	flag.StringVar(&cfg.Addr, "addr", "127.0.0.1:7070", "endereço HTTP (mantenha em localhost: o agente controla os aparelhos)")
	flag.StringVar(&cfg.AdbBin, "adb", "adb", "binário do adb")
	flag.StringVar(&cfg.ScrcpyServer, "scrcpy-server", os.Getenv("SCRCPY_SERVER_PATH"), "caminho do scrcpy-server "+scrcpyVersion+" (vazio = o embutido)")
	flag.StringVar(&cfg.StateDir, "state", "state", "pasta de estado (linhas de base, quarentena, auditoria)")
	flag.StringVar(&cfg.WebDir, "web", "", "pasta com o build do painel (web/dist) para servir junto, opcional")
	profilePath := flag.String("profile", "fleet.json", "perfil da frota: apps obrigatórios e configurações")
	controlURL := flag.String("control-url", "", "servidor de controle para o sinal de vida (vazio = desligado)")
	agentID := flag.String("agent-id", "", "id deste agente no servidor de controle (padrão: nome do computador)")
	controlToken := flag.String("control-token", os.Getenv("REALCLOUD_CONTROL_TOKEN"), "token do servidor de controle")
	webrtcPort := flag.Int("webrtc-port", 7071, "porta UDP e TCP do vídeo direto por WebRTC (0 = desligado); abra/encaminhe no roteador para quem aluga de fora")
	platformURL := flag.String("platform-url", "", "WebSocket da plataforma, ex.: wss://api.real.cloud/v1/agent/connect (vazio = desligado)")
	platformTokenFile := flag.String("platform-token-file", "", "arquivo com o token do host (padrão: <state>/platform.token; ou REALCLOUD_PLATFORM_TOKEN)")
	flag.IntVar(&cfg.MaxSize, "max-size", 1024, "maior dimensão do vídeo, em pixels")
	flag.IntVar(&cfg.BitRate, "bitrate", 2_000_000, "bitrate inicial do vídeo, em bits/s (no WebRTC ele segue a banda de quem assiste, entre -min-bitrate e -max-bitrate)")
	flag.IntVar(&cfg.MinBitRate, "min-bitrate", 400_000, "bitrate mínimo do vídeo quando a banda de quem assiste cai, em bits/s")
	flag.IntVar(&cfg.MaxBitRate, "max-bitrate", 4_000_000, "bitrate máximo do vídeo quando sobra banda, em bits/s")
	flag.StringVar(&cfg.VideoCodecOpts, "video-codec-options", "", "opções do MediaCodec (video_codec_options do scrcpy; no A06, bitrate-mode e video-qp-max derrubam o encoder)")
	flag.IntVar(&cfg.MaxFPS, "max-fps", 0, "fps máximo (0 = padrão do aparelho; evite em Samsung)")
	flag.Float64Var(&cfg.TempNoNewSession, "temp-limit", 40, "°C da bateria a partir do qual não abre sessão nova (Samsung recomenda uso até 35 °C; a carga de lítio vai normal até ~45 °C)")
	flag.Float64Var(&cfg.TempCritical, "temp-critical", 43, "°C da bateria considerado crítico (alerta no painel), abaixo dos ~45 °C em que a carga reduz")
	flag.Float64Var(&cfg.PricePerMinute, "price", 0.10, "R$ por minuto, só para exibir o custo da sessão")
	flag.DurationVar(&cfg.WipeAfter, "wipe-after", 5*time.Minute, "aparelho de host com administrador: apaga os apps do locatário depois deste tempo sem sinal do agente")
	flag.DurationVar(&cfg.IdleEnd, "idle-end", 10*time.Minute, "sessão sem a aba do locatário conectada encerra depois deste tempo (a cobrança pausa enquanto isso)")
	flag.DurationVar(&cfg.MaxSession, "max-session", 4*time.Hour, "duração máxima de uma sessão (0 = sem limite)")
	heavyMax := flag.Int("heavy-max", 0, "máximo de celulares preparando perfil ou em teste ao mesmo tempo (0 = todos; só para hub USB com fonte fraca)")
	flag.DurationVar(&cfg.SmokeEvery, "smoke-every", 24*time.Hour, "smoke test automático: sem relatório roda assim que o celular estiver livre; relatório velho roda de madrugada (0 = desligado)")
	flag.DurationVar(&cfg.LostGrace, "lost-grace", 90*time.Second, "tempo sem o aparelho no USB até encerrar a sessão dele")
	flag.StringVar(&cfg.HostAPK, "host-apk", "", "APK do app do celular (vazio = o embutido no agente, assinado com a chave de produção)")
	logFile := flag.String("log-file", "", "grava o log neste arquivo (Windows: o agente roda sem console)")
	stdio := flag.Bool("stdio", false, "com \"realagent mcp\": MCP pelo stdin/stdout (o Claude Code abre o agente); se outra cópia já ocupa a porta, repassa para ela")
	autoUpdate := flag.Bool("auto-update", true, "atualiza sozinho quando sai versão nova (só o binário de release na pasta do instalador; REALCLOUD_NO_AUTOUPDATE=1 desliga)")
	flag.Parse()
	setHeavyMax(*heavyMax)
	if personal {
		stateSet := false
		flag.Visit(func(f *flag.Flag) { stateSet = stateSet || f.Name == "state" })
		if dir, err := os.UserConfigDir(); err == nil && !stateSet {
			cfg.StateDir = filepath.Join(dir, "realagent") // doesn't create "state" in the folder of whoever ran it
		}
	}

	if *logFile != "" {
		f, err := openLogFile(*logFile)
		if err != nil {
			log.Fatalf("log: %v", err)
		}
		log.SetOutput(f)
		redirectStderr(f)
	}
	log.Printf("realagent %s (%s/%s)", agentVersion, runtime.GOOS, runtime.GOARCH)

	// the local port before anything else: a second copy of the agent stops here, without competing for the phones
	ln, err := net.Listen("tcp", cfg.Addr)
	if err != nil && personal && *stdio {
		// there is already an agent running (another Claude window, or the host's agent): use its MCP
		log.Printf("porta %s ocupada: MCP repassado para o agente que já está rodando", cfg.Addr)
		if err := serveMCPStdio(context.Background(), os.Stdin, os.Stdout, proxyMCP(cfg.Addr)); err != nil {
			log.Print(err)
		}
		return
	}
	if err != nil {
		log.Fatalf("ouvir em %s: %v (outra cópia do agente já está rodando?)", cfg.Addr, err)
	}

	if p, err := exec.LookPath(cfg.AdbBin); err != nil {
		if runtime.GOOS == "windows" {
			log.Fatalf("adb não encontrado (%s). Rode o instalador de novo: irm https://real.cloud/install.ps1 | iex", cfg.AdbBin)
		}
		log.Fatalf("adb não encontrado (%s). Instale: brew install --cask android-platform-tools", cfg.AdbBin)
	} else {
		cfg.AdbBin = p
	}
	store, err := NewStore(cfg.StateDir)
	if err != nil {
		log.Fatal(err)
	}
	if cfg.ScrcpyServer == "" {
		if cfg.ScrcpyServer, err = scrcpyServerFile(cfg.StateDir); err != nil {
			log.Fatalf("gravar o scrcpy-server embutido: %v", err)
		}
	}
	adb := &ADB{Bin: cfg.AdbBin}
	reg := NewRegistry(adb, store, cfg)
	streams := NewStreamManager(adb, cfg)
	reg.streams = streams
	streams.Virtual = reg.wantsVirtual
	streams.Main = reg.wantsMain
	streams.Audio = reg.wantsAudio
	streams.OnReady = reg.onStreamReady
	profile, err := LoadProfile(*profilePath)
	if err != nil {
		log.Fatal(err)
	}
	reg.profile = profile
	log.Printf("perfil da frota: %d apps obrigatórios (%s)", len(profile.Apps), strings.Join(profile.Packages(), ", "))

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	// auto-update (update.go): exits like a normal shutdown and starts the new binary at the end
	ctx, restartCancel := context.WithCancel(ctx)
	var restartExe atomic.Value
	go reg.Run(ctx)
	if runtime.GOOS == "windows" {
		go usbDriverHint(ctx, reg)
	}
	if personal {
		*platformURL, *controlURL, *webrtcPort = "", "", 0
	}
	prov := NewProvisioner(reg, profile, cfg.StateDir)
	if !personal {
		reg.policySaved = prov.PolicySaved
		go prov.Run(ctx) // rental phone: the fleet's apps and settings (fleet.json)
	}
	if *controlURL != "" {
		if *agentID == "" {
			*agentID, _ = os.Hostname()
		}
		log.Printf("sinal de vida para %s como %q", *controlURL, *agentID)
		go reg.RunHeartbeat(ctx, strings.TrimRight(*controlURL, "/"), *agentID, *controlToken)
	}

	mux := http.NewServeMux()
	api := &API{reg: reg, streams: streams, adb: adb, store: store, cfg: cfg}
	var portmap *PortMapper
	if *webrtcPort > 0 {
		rtc, err := NewRTC(api, *webrtcPort)
		if err != nil {
			log.Fatal(err)
		}
		api.rtc = rtc
		// opens the router port on its own (UPnP/NAT-PMP): the host doesn't need to touch anything
		portmap = NewPortMapper(*webrtcPort)
		go portmap.Run(ctx)
	}
	api.Routes(mux)
	// local MCP: your own phones (no platform, or in debug mode), only from this computer
	mcpLocal := newLocalMCP(reg, adb, *platformURL != "")
	mux.Handle("/mcp", mcpLocal)
	if personal && *stdio {
		log.Printf("modo pessoal: MCP pelo stdio (e também em http://%s/mcp)", cfg.Addr)
	} else if personal {
		log.Printf("modo pessoal: MCP em http://%s/mcp (Claude Code: claude mcp add --transport http realagent http://%s/mcp)", cfg.Addr, cfg.Addr)
	}
	if *platformURL != "" {
		if *platformTokenFile == "" {
			*platformTokenFile = filepath.Join(cfg.StateDir, "platform.token")
		}
		token, err := loadPlatformToken(*platformTokenFile)
		if err != nil {
			log.Fatal(err)
		}
		n := store.EnableRemoteAudit()
		log.Printf("auditoria vai para a plataforma (%d eventos na fila); nada fica no audit.log do host", n)
		plat := &Platform{url: *platformURL, token: token, reg: reg, cfg: cfg, rtc: api.rtc, portmap: portmap}
		prov.SetSource(newAPKSource(*platformURL, token))
		upd := NewUpdater(reg, !*autoUpdate || os.Getenv("REALCLOUD_NO_AUTOUPDATE") == "1", func(exe string) {
			restartExe.Store(exe)
			restartCancel()
		})
		if upd != nil {
			plat.OnUp, plat.OnUpdate = upd.Connected, upd.Notify
			go upd.Run(ctx)
		}
		if rtc := api.rtc; rtc != nil {
			// smoke's network step: short-lived relay credential via the platform + client only via the relay
			reg.netProbe = func(ctx context.Context, serial, sessionID string) (string, error) {
				servers, err := plat.ICEServers(ctx)
				if err != nil {
					return "", err
				}
				return rtc.ProbeRelay(ctx, serial, sessionID, servers)
			}
		}
		go plat.Run(ctx)
	}

	if cfg.WebDir != "" {
		abs, _ := filepath.Abs(cfg.WebDir)
		mux.Handle("/", http.FileServer(http.Dir(abs)))
		log.Printf("servindo painel de %s", abs)
	}

	srv := &http.Server{Addr: cfg.Addr, Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	go func() {
		<-ctx.Done()
		log.Print("encerrando: parando streams")
		streams.StopAll()
		shut, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		srv.Shutdown(shut)
	}()
	log.Printf("realagent ouvindo em http://%s · adb=%s · scrcpy-server=%s", cfg.Addr, cfg.AdbBin, cfg.ScrcpyServer)
	if personal && *stdio {
		// Claude Code talks over stdin/stdout; once stdin is closed (Claude exited), the agent shuts down
		go srv.Serve(ln)
		if err := serveMCPStdio(ctx, os.Stdin, os.Stdout, mcpLocal.handle); err != nil {
			log.Print(err)
		}
		stop()
		streams.StopAll()
		return
	}
	if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
	if exe, _ := restartExe.Load().(string); exe != "" {
		log.Printf("atualização: subindo %s", exe)
		if err := relaunch(exe, os.Args[1:]); err != nil {
			// the manager (launchd/systemd/Task Scheduler) starts it again; exiting with an error helps systemd
			log.Printf("atualização: reiniciar: %v; saindo para o gerenciador subir de novo", err)
			os.Exit(1)
		}
	}
}

// openLogFile opens the log in append mode; above 20 MB it keeps the previous one as .1.
func openLogFile(path string) (*os.File, error) {
	if st, err := os.Stat(path); err == nil && st.Size() > 20<<20 {
		os.Rename(path, path+".1")
	}
	os.MkdirAll(filepath.Dir(path), 0o755)
	return os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
}

// usbDriverHint: on Windows the phone only shows up in adb with the manufacturer's USB driver. With
// no device after a few minutes, it leaves the hint in the log (the installer shows the same one right away).
func usbDriverHint(ctx context.Context, reg *Registry) {
	select {
	case <-ctx.Done():
		return
	case <-time.After(3 * time.Minute):
	}
	if len(reg.Snapshot()) == 0 {
		log.Print(usbDriverHintText)
	}
}

const usbDriverHintText = "nenhum celular no adb. No Windows o celular precisa do driver USB do fabricante: " +
	"Samsung: https://developer.samsung.com/android-usb-driver · Google Pixel: https://developer.android.com/studio/run/win-usb · " +
	"outras marcas: https://developer.android.com/studio/run/oem-usb. Confira também a depuração USB ligada e o cabo de dados."
