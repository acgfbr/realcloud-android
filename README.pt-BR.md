<p align="right">
  <a href="README.md"><img src=".github/flags/us.svg" width="19" height="10" alt=""> English</a> ·
  <img src=".github/flags/br.svg" width="20" height="14" alt=""> <b>Português (Brasil)</b>
</p>

# realagent

<p align="center"><img src=".github/banner.jpg" alt="Pixel, o mascote da Real Cloud, segurando um Android ligado a um notebook" width="100%"></p>

**Deixe o Claude Code usar o seu celular Android de verdade.** Ligue o celular no computador pelo USB, acrescente uma linha no Claude Code e peça para ele abrir apps, ler a tela, tocar, deslizar e digitar, no aparelho real, não num emulador.

O `realagent` é um binário único para macOS, Linux e Windows. Ele conversa com o celular pelo `adb` e oferece um servidor [MCP](https://modelcontextprotocol.io) com as ferramentas `mobile_*`. Sem conta, sem nuvem, nada instalado no celular.

É o núcleo do runtime Android da [Real Cloud](https://real.cloud), com o código aberto.

## Sobre a Real Cloud

A [Real Cloud](https://real.cloud) aluga celulares Android de verdade por minuto, direto do navegador, com API e servidor MCP para agentes de IA. Quem tem celular pode cadastrar os seus e ganhar com eles.

O `realagent` é o coração do nosso runtime Android: o mesmo código que encontra os celulares, controla pelo `adb`, lê a tela e executa as ações na Real Cloud. Abrimos o código para qualquer pessoa automatizar o próprio celular com um agente de IA, e para quem cadastra celulares poder ler exatamente o que roda no computador dele.

## Começo rápido

**1. Ligue a depuração USB no celular.** Configurações → Sobre o telefone → toque 7 vezes em *Número da versão* → volte → Opções do desenvolvedor → *Depuração USB*. Plugue o celular e toque em **Permitir** no aviso.

**2. Instale o `adb`.**

| Sistema | Comando |
|---|---|
| macOS | `brew install --cask android-platform-tools` |
| Ubuntu / Debian | `sudo apt install adb` |
| Windows | Baixe o [Platform Tools](https://developer.android.com/tools/releases/platform-tools) e ponha a pasta no `PATH` |

Confira com `adb devices`: o celular deve aparecer como `device`.

**3. Baixe o `realagent`** na [versão mais recente](https://github.com/acgfbr/realcloud-android/releases/latest):

| Sistema | Arquivo |
|---|---|
| macOS (Apple Silicon) | `realagent-darwin-arm64` |
| macOS (Intel) | `realagent-darwin-amd64` |
| Linux (x86_64) | `realagent-linux-amd64` |
| Linux (ARM64) | `realagent-linux-arm64` |
| Windows | `realagent-windows-amd64.exe` |

```bash
# macOS / Linux: ponha no PATH
chmod +x realagent-darwin-arm64
sudo mv realagent-darwin-arm64 /usr/local/bin/realagent
xattr -d com.apple.quarantine /usr/local/bin/realagent   # só no macOS
```

**4. Acrescente no Claude Code.**

```bash
claude mcp add --scope user realagent -- realagent mcp -stdio
```

Abra o Claude Code e rode `/mcp`: o `realagent` deve aparecer conectado. O Claude Code liga e desliga o agente sozinho.

## Usando no Claude Code

É só pedir com as suas palavras. Alguns pedidos que funcionam bem:

```text
Tire uma captura do meu celular e me diga o que está na tela.
```

```text
No meu celular, abra o YouTube, pesquise "lofi hip hop" e toque o primeiro resultado.
```

```text
Abra as Configurações do meu celular e me diga a versão do Android e quanto armazenamento está livre.
```

```text
Abra https://example.com no meu celular e veja se a página fica certa no celular.
Tire captura de tudo que parecer quebrado.
```

```text
Teste o meu app com.example.loja no celular: abra, ponha o primeiro produto no carrinho,
vá até o pagamento e pare antes de pagar. Conte cada passo que falhar ou parecer errado,
com capturas.
```

```text
Liste os apps do meu celular que eu consigo abrir.
```

O que acontece por trás:

```text
❯ No meu celular, abra o YouTube e pesquise "lofi hip hop".

● realagent - mobile_launch_app (packageName: "com.google.android.youtube")
  ⎿ opened com.google.android.youtube
● realagent - mobile_list_elements_on_screen
  ⎿ {"width":1080,"height":2400,"elements":[{"desc":"Pesquisar","x":905,"y":180,"clickable":true}, …]}
● realagent - mobile_click_on_screen_at_coordinates (x: 905, y: 180)
● realagent - mobile_type_keys (text: "lofi hip hop", submit: true)
● realagent - mobile_take_screenshot
  ⎿ [imagem]

● O YouTube está aberto com os resultados de "lofi hip hop". O primeiro é …
```

**Dicas**

- O Claude Code pergunta antes de cada ferramenta. Para não perguntar mais neste servidor, rode `/permissions` e libere `mcp__realagent`.
- Com mais de um celular plugado, diga qual ("no Galaxy…") ou deixe o Claude chamar `mobile_list_available_devices` antes.
- `mobile_list_elements_on_screen` dá as coordenadas exatas e erra menos que adivinhar pela captura.
- `mobile_type_keys` digita só ASCII (limite do `input text` do Android): ainda sem acento nem emoji.
- Apps de banco e de vídeo protegido podem aparecer pretos na captura (o app bloqueia).

### Outros jeitos de conectar

Deixe o agente rodando e conecte por HTTP:

```bash
realagent mcp                       # serve http://127.0.0.1:7070/mcp
claude mcp add --transport http realagent http://127.0.0.1:7070/mcp
```

Ou compartilhe com o time no `.mcp.json` do projeto:

```json
{
  "mcpServers": {
    "realagent": { "command": "realagent", "args": ["mcp", "-stdio"] }
  }
}
```

Qualquer cliente MCP funciona (Cursor, Claude Desktop, VS Code): use o comando `realagent mcp -stdio`.

## Ferramentas

| Ferramenta | O que faz |
|---|---|
| `mobile_list_available_devices` | Celulares plugados e se dá para controlar |
| `mobile_get_screen_size` | Tamanho da tela em pixels |
| `mobile_take_screenshot` | Captura (JPEG) da tela de verdade |
| `mobile_list_elements_on_screen` | Textos, botões e campos da tela, com a coordenada para tocar |
| `mobile_list_apps` | Apps que dá para abrir |
| `mobile_launch_app` | Abre um app pelo nome do pacote |
| `mobile_open_url` | Abre um link http(s) |
| `mobile_click_on_screen_at_coordinates` | Toque |
| `mobile_double_tap_on_screen` | Toque duplo |
| `mobile_long_press_on_screen_at_coordinates` | Toque longo |
| `mobile_swipe_on_screen` | Desliza para cima, baixo, esquerda ou direita |
| `mobile_type_keys` | Digita no campo em foco (e aperta Enter, se pedir) |
| `mobile_press_button` | BACK (voltar), HOME (início), APP_SWITCH (recentes), ENTER, volume, setas |

Os nomes seguem o [mobile-mcp](https://github.com/mobile-next/mobile-mcp): pedidos e skills feitos para ele funcionam aqui também.

## É seguro no meu celular pessoal?

Sim, com o cuidado de sempre com qualquer coisa que controla o seu celular:

- **O `realagent mcp` não muda nada no celular.** Ele só usa o `adb` para capturar a tela, ler o que está nela, tocar, digitar e abrir apps. Nenhuma configuração alterada, nenhum app instalado, nada fica para trás.
- **O que está na tela vai para o seu modelo de IA**, como colar uma captura no chat. Feche o que for privado antes de pedir.
- **A IA age com as suas contas.** Ela pode mandar mensagem ou comprar algo se você pedir (ou se entender errado). Mantenha a confirmação do Claude Code ligada para o que importa.
- **Só o seu computador alcança o agente.** O servidor escuta em `127.0.0.1`, recusa outras máquinas e recusa pedidos de sites abertos no navegador.
- **Depuração USB é poderosa.** Desligue quando não estiver usando. Alguns apps de banco não abrem com as opções do desenvolvedor ligadas.
- Use `realagent mcp` no celular pessoal. Os outros modos do binário são para celulares dedicados à [Real Cloud](https://real.cloud).

## Compilar

Precisa do Go 1.27+.

```bash
cd agent
go build -o realagent .
go test ./...
./realagent mcp -stdio
```

As partes Android ficam em `android/` (cada pasta tem um `build.sh`; precisa do Android SDK). O app do celular embutido no binário (`agent/hostapk`) é assinado pela Real Cloud e não é usado pelo `realagent mcp`.

| Pasta | O que é |
|---|---|
| `agent/` | O agente (Go): celulares, `adb`, MCP, vídeo e controle |
| `android/scrcpy-server/` | Servidor do [scrcpy](https://github.com/Genymobile/scrcpy) 5.0.1 com um patch pequeno (muda o bitrate com o encoder rodando) |
| `android/ui-server/` | Leitor rápido da tela no próprio celular |
| `android/host-splash/` | App do celular |

## Contribuir

Issues e pull requests são bem-vindos. Leia antes o [CONTRIBUTING.md](CONTRIBUTING.md); os commits precisam do DCO (`git commit -s`). Siga o [Código de Conduta](CODE_OF_CONDUCT.md). Achou uma falha de segurança? Veja o [SECURITY.md](SECURITY.md) e não abra issue pública.

## Licença

[Apache License 2.0](LICENSE). Inclui código do [scrcpy](https://github.com/Genymobile/scrcpy) (Apache 2.0, © Genymobile e Romain Vimont); veja o [NOTICE](NOTICE).
