// Command fakeapple runs internal/apiclient/real/appletest as a standalone
// server for scripts/e2e.sh. It prints the base URL and serves until
// interrupted. Development use only.
package main

import (
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/Stinger911/iSync/internal/apiclient/real/appletest"
)

func main() {
	appleID := flag.String("apple-id", "e2e@example.com", "fake Apple ID")
	password := flag.String("password", "e2e-password", "fake password")
	code := flag.String("2fa", "", "require this two-factor code")
	flag.Parse()

	srv := appletest.New(appletest.Options{AppleID: *appleID, Password: *password, TwoFactorCode: *code, AcceptedCodeAs409: true})
	defer srv.Close()
	fmt.Println(srv.URL)
	_ = os.Stdout.Sync()

	ch := make(chan os.Signal, 1)
	signal.Notify(ch, os.Interrupt, syscall.SIGTERM)
	<-ch
}
