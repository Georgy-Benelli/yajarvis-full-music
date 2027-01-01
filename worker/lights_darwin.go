package main

import "context"

// macOS runs the parser and playback tests without the Linux LED devices.
func runLights(ctx context.Context, _ *nativeArtwork, _ *activity) { <-ctx.Done() }
