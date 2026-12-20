package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/Lenart12/tether-mcp/internal/fileops"
	"github.com/Lenart12/tether-mcp/internal/media"
)

const extractTimeout = 15 * time.Second

func main() {
	if len(os.Args) < 2 || os.Args[1] == "" {
		printUsage(os.Stderr)
		os.Exit(2)
	}

	switch os.Args[1] {
	case "search":
		os.Exit(runSearch(os.Args[2:], os.Stdout, os.Stderr))
	case "listdir":
		os.Exit(runListDir(os.Args[2:], os.Stdout, os.Stderr))
	default:
		if len(os.Args) != 2 {
			printUsage(os.Stderr)
			os.Exit(2)
		}
		os.Exit(runExtract(os.Args[1], os.Stdout, os.Stderr))
	}
}

func printUsage(w io.Writer) {
	fmt.Fprintln(w, "usage: tether-extract <file>")
	fmt.Fprintln(w, "       tether-extract search -root <path> [-pattern <regex>] [-glob <glob>] [-max-results <n>] [-home <dir>] [-display-root <path>]")
	fmt.Fprintln(w, "       tether-extract listdir [-home <dir>] <dir>")
}

func runExtract(filePath string, stdout, stderr io.Writer) int {
	ctx, cancel := context.WithTimeout(context.Background(), extractTimeout)
	defer cancel()

	out, err := media.ExtractFile(ctx, filePath, media.DefaultLimits())
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}

	if _, err := io.WriteString(stdout, out); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	return 0
}

func runSearch(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("search", flag.ExitOnError)
	fs.SetOutput(stderr)

	root := fs.String("root", "", "root directory or file to search (required)")
	displayRoot := fs.String("display-root", "", "optional display prefix for matched paths")
	pattern := fs.String("pattern", "", "RE2 regex to search inside non-binary files")
	glob := fs.String("glob", "", "optional glob filter on relative paths")
	maxResults := fs.Int("max-results", fileops.DefaultSearchMaxResults, "maximum results to return (hard cap 500)")
	home := fs.String("home", "", "home directory for default denied search paths (defaults to os.UserHomeDir)")

	_ = fs.Parse(args)

	if *root == "" {
		fmt.Fprintln(stderr, "search: -root is required")
		return 2
	}

	homeDir := *home
	if homeDir == "" {
		homeDir, _ = os.UserHomeDir()
	}

	res, err := fileops.Search(context.Background(), fileops.SearchOptions{
		Root:        *root,
		DisplayRoot: *displayRoot,
		Pattern:     *pattern,
		Glob:        *glob,
		MaxResults:  *maxResults,
		DeniedDirs:  fileops.DefaultDeniedSearchDirs(homeDir),
	})
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}

	if _, err := io.WriteString(stdout, res.Format()); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	return 0
}

func runListDir(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("listdir", flag.ExitOnError)
	fs.SetOutput(stderr)

	home := fs.String("home", "", "home directory for default denied search paths (defaults to os.UserHomeDir)")

	_ = fs.Parse(args)

	if fs.NArg() != 1 || fs.Arg(0) == "" {
		fmt.Fprintln(stderr, "usage: tether-extract listdir [-home <dir>] <dir>")
		return 2
	}

	homeDir := *home
	if homeDir == "" {
		homeDir, _ = os.UserHomeDir()
	}

	out, err := fileops.ListDir(fs.Arg(0), fileops.DefaultDeniedSearchDirs(homeDir))
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}

	if _, err := io.WriteString(stdout, out); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	return 0
}
