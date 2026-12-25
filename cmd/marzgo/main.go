// Command marzgo runs the Go node with one managed Xray backend.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"runtime/debug"
	"strings"
	"syscall"

	"github.com/joho/godotenv"

	"marzgo/internal/app"
)

// version is set at build time with -ldflags "-X main.version=0.1.0".
var version = ""

// buildVersion reports the release version, falling back to the module
// version Go stamps from the Git checkout, and to "dev" when there is none.
func buildVersion() string {
	if version != "" {
		return version
	}
	if info, ok := debug.ReadBuildInfo(); ok && info.Main.Version != "" && info.Main.Version != "(devel)" {
		return strings.TrimPrefix(info.Main.Version, "v")
	}
	return "dev"
}

func main() {
	// The image's binary has a file capability, so Linux marks the process
	// secure and Go hides crash stack traces unless the program asks for them.
	debug.SetTraceback("single")
	check := flag.Bool("check", false, "validate configuration and TLS without starting the node")
	showVersion := flag.Bool("version", false, "print the Marzgo version and exit")
	flag.Parse()
	if flag.NArg() != 0 {
		flag.Usage()
		os.Exit(2)
	}
	if *showVersion {
		fmt.Println("marzgo", buildVersion())
		return
	}
	if err := godotenv.Load(); err != nil && !errors.Is(err, os.ErrNotExist) {
		slog.Error("load .env", "error", err)
		os.Exit(1)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := app.Run(ctx, *check, buildVersion())
	interrupted := ctx.Err() != nil
	stop()
	if err != nil && (*check || !interrupted) {
		slog.Error("node stopped", "error", err)
		os.Exit(1)
	}
}
