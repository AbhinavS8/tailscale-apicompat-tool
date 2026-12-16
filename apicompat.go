//core logic

package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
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

	fs := flag.NewFlagSet("apicompat", flag.ExitOnError)

	var baseVersion string
	fs.StringVar(&baseVersion, "base", "", "previous version to compare with")

	if err := fs.Parse(args); err != nil {
		return false, err
	}

	modRoot, err := findModuleRoot(dir)
	if err != nil {
		return false, err
	}

	release, err := loadLocalModule(ctx, modRoot)
	if err != nil {
		return false, err
	}

	base, err := loadDownloadedModule(ctx, baseVersion)
	if err != nil {
		return false, err
	}

	report, err := makeReleaseReport(ctx, base, release)
	if err != nil {
		return false, err
	}
	// if _, err := fmt.Fprint(w, report.String()); err != nil {
	// 	return false, err
	// }
	// return report.isSuccessful(), nil

	fmt.Println(report)
	return true,nil;
}

func findModuleRoot(dir string) (string, error) {
	d := filepath.Clean(dir)
	for {
		if fi, err := os.Stat(filepath.Join(d, "go.mod")); err == nil && !fi.IsDir() {
			return dir, nil
		}
		parent := filepath.Dir(d)
		if parent == d {
			break
		}
		d = parent
	}
	return "", fmt.Errorf("%s: cannot find go.mod file", dir)
}

func loadLocalModule(ctx context.Context, modRoot string) (m moduleInfo, err error) {
	return moduleInfo{}, nil
}

func loadDownloadedModule(ctx context.Context, version string) (m moduleInfo, err error) {
	return moduleInfo{}, nil
}

func makeReleaseReport(ctx context.Context, base, release moduleInfo) (report, error) {
	return report{}, nil
}
