//go:build linux && aistudio_native && (amd64 || arm64)

// Package aistudioapi embeds the matching console only in signed native builds.
package aistudioapi

import "embed"

//go:embed static/index.html static/assets/*
var NativeConsole embed.FS
