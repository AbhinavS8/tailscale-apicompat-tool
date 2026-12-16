//core logic

package main

import (
	"context"
	"io"
	"log"
	"os"
)

func main() {
	log.SetFlags(0)
	log.SetPrefix("apicompat: ")
	wd, err := os.Getwd()
	if err != nil {
		log.Fatal(err)
	}
	ctx := context.WithValue(context.Background(), "env", append(os.Environ(), "GO111MODULE=on"))
	success, err := runCheck(ctx, os.Stdout, wd, os.Args[1:])
	if err != nil {
		log.Fatal(err)
	}
	if !success {
		os.Exit(1)
	}
}

type moduleInfo struct {
}

type report struct {
}

func runCheck(ctx context.Context, w io.Writer, dir string, args []string) (success bool, err error) {
	return true, nil
}

func loadLocalModule(ctx context.Context, modRoot, repoRoot, version string) (m moduleInfo, err error) {
	return moduleInfo{}, nil
}

func loadDownloadedModule(ctx context.Context, modPath, version, max string) (m moduleInfo, err error) {
	return moduleInfo{}, nil
}

func makeReleaseReport(ctx context.Context, base, release moduleInfo) (report, error) {
	return report{}, nil
}
