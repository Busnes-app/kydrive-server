// Command vault-conformance exports the vault rollback-protection conformance fixtures
// (pkg/vaultclient/vaulttest) as JSON, for clients that run the suite outside Go. The
// checkpoints are signed at export time and clients accept them for five minutes, so export
// just before each run. They hold throwaway private keys: treat an export as test credentials.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"time"

	"github.com/Busnes-app/kydrive-server/pkg/vaultclient/vaulttest"
)

func main() {
	out := flag.String("o", "", "write the fixtures to this file instead of standard output")
	flag.Parse()
	if err := export(*out); err != nil {
		fmt.Fprintln(os.Stderr, "vault-conformance:", err)
		os.Exit(1)
	}
}

func export(path string) error {
	fixtures, err := vaulttest.Generate(time.Now())
	if err != nil {
		return err
	}
	data, err := json.Marshal(fixtures)
	if err != nil {
		return err
	}
	data = append(data, '\n')
	if path == "" {
		_, err = os.Stdout.Write(data)
		return err
	}
	// The fixtures hold throwaway private keys: keep the file owner-only even if it existed.
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return err
	}
	return os.Chmod(path, 0o600)
}
