//go:build !linux || !(amd64 || arm64)

package main

import (
	"context"
	"time"
)

func dropCache(context.Context, string, time.Time) {}
