//go:build !realcloud

package main

// Build público: sem fonte extra de APKs; o perfil copia os apps de outro celular da frota.
func newAPKSource(string, string) apkSource { return nil }
