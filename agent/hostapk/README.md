# hostapk

App do celular (`android/host-splash`) embutido no agente com `go:embed`. **Não editar à mão.**

O `android/host-splash/build.sh` gera os dois arquivos quando a chave de produção existe em `~/.config/realcloud/apk`:

- `real-cloud-host.apk`: assinado com a chave da Real Cloud. A rotação a partir da chave de depuração usa o APK Signature Scheme v3, para os celulares que já têm o app atualizarem sem desinstalar.
- `VERSION`: o `versionCode` desse APK. O agente instala nos celulares que têm versão menor.

Para trocar o app: mudar o código, subir `android:versionCode` no manifesto, rodar `build.sh` e recompilar o agente.
