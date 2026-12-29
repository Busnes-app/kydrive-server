// Command older-release drives the store of the release it is compiled into, for
// TestRealOlderRelease: scripts/test-older-release.sh puts it into that release's source tree.
//
// It opens the PostgreSQL database of its arguments (DSN, staff org), answers "open" or the error, and
// then answers each line of its input, a command and its arguments, with a line of its own.
package main

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/config"
	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/store"
)

func main() {
	ctx := context.Background()
	st, err := store.Open(ctx, config.DatabaseConfig{Driver: "postgres", DSN: os.Args[1], Tenancy: drive.TenancyMulti, StaffOrg: os.Args[2]}, bytes.Repeat([]byte{7}, 32))
	if err != nil {
		say(err.Error())
		os.Exit(1)
	}
	defer st.Close()
	say("open")
	for in := bufio.NewScanner(os.Stdin); in.Scan(); {
		out, err := do(ctx, st, strings.Fields(in.Text()))
		if err != nil {
			out = "error: " + err.Error()
		}
		say(out)
	}
}

func say(line string) { fmt.Println(strings.ReplaceAll(line, "\n", " ")) }

// at reads a time given in Unix seconds.
func at(s string) time.Time {
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		panic(err)
	}
	return time.Unix(n, 0)
}

func do(ctx context.Context, st store.Store, args []string) (string, error) {
	d, none := st.Drive(), store.LogoutToken{}
	switch args[0] {
	case "sign-out": // SID, org, when its record runs out
		_, err := st.Sessions().EndSSOSession(ctx, args[1], args[2], at(args[3]), none)
		return "ok", err
	case "sign-out-everywhere": // subject, cutoff, when its record runs out
		return "ok", st.Sessions().EndSSOSubject(ctx, "kysignon", args[1], at(args[2]), at(args[3]), none)
	case "lost-devices": // subject, org, cutoff
		_, err := st.Sessions().EndLinkedDevices(ctx, "kysignon", args[1], args[2], at(args[3]), drive.LinksWiped, none)
		return "ok", err
	case "prune": // when
		return "ok", d.PruneDevices(ctx, at(args[1]))
	case "unlink": // user, device
		return "ok", d.RevokeDevice(ctx, args[1], args[2], false, false)
	case "delete": // user
		return "ok", st.Users().DeleteDirectoryUser(ctx, args[1], 0, time.Time{})
	case "purge":
		_, err := d.PurgeOrgs(ctx)
		return "ok", err
	case "devices": // user
		list, err := d.Devices(ctx, args[1])
		return strconv.Itoa(len(list)), err
	case "auth": // token
		who, err := d.DeviceAuth(ctx, args[1], func(string, *drive.DeviceKey) error { return nil })
		return who.UserID, err
	}
	return "", fmt.Errorf("unknown command %q", args[0])
}
