package main

// Teclas que quem aluga pode mandar (Fase 2, permissões por papel). A tecla vai pelo scrcpy para a
// tela virtual da sessão, mas as teclas de sistema o Android trata no aparelho inteiro: Liga/desliga
// apaga a tela do host (segurar abre o menu de desligar), volume e mudo mexem no som do celular,
// câmera, assistente, configurações, brilho, chamada... Só o painel local do host (sessão de
// depuração) manda essas. Quem aluga fica com navegação e edição de texto.
var renterKeys = func() map[int32]bool {
	m := map[int32]bool{
		3: true, 4: true, 187: true, // início, voltar, recentes (na tela virtual, início/recentes abrem o seletor)
		19: true, 20: true, 21: true, 22: true, // setas
		61: true, 62: true, 66: true, 67: true, 111: true, 112: true, // tab, espaço, enter, apagar, esc, apagar à frente
		92: true, 93: true, 122: true, 123: true, // page up/down, início/fim da linha
		277: true, 278: true, 279: true, // recortar, copiar, colar
	}
	for k := int32(7); k <= 16; k++ { // 0–9
		m[k] = true
	}
	for k := int32(29); k <= 56; k++ { // A–Z, vírgula, ponto (Ctrl+A/C/X/Y/Z)
		m[k] = true
	}
	for k := int32(68); k <= 77; k++ { // ` - = [ ] \ ; ' / @
		m[k] = true
	}
	m[81] = true // +
	return m
}()

// keyAllowed: tecla mandada na sessão. Sessão de depuração (painel local do host) pode tudo.
func keyAllowed(debug bool, key int32) bool {
	return debug || renterKeys[key]
}
