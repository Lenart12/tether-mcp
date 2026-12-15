package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/Lenart12/tether-mcp/internal/media"
)

const extractTimeout = 15 * time.Second

func main() {
	if len(os.Args) != 2 || os.Args[1] == "" {
		fmt.Fprintln(os.Stderr, "usage: tether-extract <file>")
		os.Exit(2)
	}

	ctx, cancel := context.WithTimeout(context.Background(), extractTimeout)
	defer cancel()

	out, err := media.ExtractFile(ctx, os.Args[1], media.DefaultLimits())
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}

	if _, err := io.WriteString(os.Stdout, out); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
