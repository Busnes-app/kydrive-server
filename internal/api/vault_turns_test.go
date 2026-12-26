package api_test

import (
	"encoding/json"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/api"
	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/testdb"
	"github.com/Busnes-app/kydrive-server/internal/vault"
	"github.com/google/uuid"
)

func (v *uploadVault) turnPath(turn string) string {
	return "/api/vaults/" + v.head.Vault + "/turns/" + turn
}

// turn asks for turn on srv and returns the answer.
func (v *uploadVault) turn(srv *api.Server, d *signer, turn string) drive.VaultTurn {
	v.t.Helper()
	w := serve(srv, d.request("PUT", v.turnPath(turn), nil))
	var out drive.VaultTurn
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || w.Code != 200 {
		v.t.Fatalf("turn: %d %s", w.Code, w.Body)
	}
	return out
}

func (v *uploadVault) wantTurn(srv *api.Server, d *signer, turn string, want drive.VaultTurn) {
	v.t.Helper()
	if got := v.turn(srv, d, turn); got != want {
		v.t.Fatalf("%+v, want %+v", got, want)
	}
}

// ago moves what is stored of a turn ms into the past.
func (v *uploadVault) ago(turn, column string, ms int) {
	v.t.Helper()
	if _, err := testdb.Open(v.t, v.cfg.Database).ExecContext(v.t.Context(), `UPDATE drive_vault_turns SET `+column+`=`+column+`-? WHERE turn_id=?`, ms, turn); err != nil {
		v.t.Fatal(err)
	}
}

var yours = drive.VaultTurn{Yours: true}

func ahead(n int) drive.VaultTurn { return drive.VaultTurn{Ahead: n} }

func TestTurnsAreTakenInOrder(t *testing.T) {
	t.Parallel()
	v := newUploadVault(t)
	one, two := v.srv, api.NewServer(v.cfg, v.st)
	a, b, c := uuid.NewString(), uuid.NewString(), uuid.NewString()
	v.wantTurn(one, v.mgrA, a, yours)
	v.wantTurn(two, v.ed, b, ahead(1))
	v.ago(b, "asked", 1) // the clock may give two the same millisecond
	v.ago(a, "asked", 2)
	v.wantTurn(one, v.mgrB, c, ahead(2))
	v.wantTurn(two, v.mgrA, a, yours)
	v.ago(b, "asked", 1000) // whoever has it keeps it
	v.wantTurn(one, v.ed, b, ahead(1))

	// Nobody takes or ends another device's: it comes first like anybody's.
	v.wantTurn(one, v.ed, a, ahead(3))
	v.call(v.ed, "DELETE", v.turnPath(a), nil, 204)
	v.wantTurn(one, v.mgrB, c, ahead(2))

	v.call(v.mgrA, "DELETE", v.turnPath(a), nil, 204)
	v.wantTurn(two, v.mgrB, c, ahead(1))
	v.wantTurn(two, v.ed, b, yours)
	v.wantTurn(one, v.mgrA, a, ahead(2)) // again, at the back
	v.call(v.mgrB, "DELETE", v.turnPath(c), nil, 204)
	v.wantTurn(one, v.mgrA, a, ahead(1))
	v.call(v.ed, "DELETE", v.turnPath(b), nil, 204)
	v.wantTurn(two, v.mgrA, a, yours)
	v.call(v.mgrA, "DELETE", v.turnPath(a), nil, 204)
	if n := v.count(`SELECT COUNT(*) FROM drive_vault_turns`); n != 0 {
		t.Fatalf("%d turns left", n)
	}
}

// Another device's request for a turn doesn't renew it.
func TestATurnIsRenewedByItsDevice(t *testing.T) {
	t.Parallel()
	v := newUploadVault(t)
	a := uuid.NewString()
	v.wantTurn(v.srv, v.mgrA, a, yours)
	v.ago(a, "seen", 10_000)
	v.turn(v.srv, v.ed, a)
	v.ago(a, "seen", 5_100)
	v.wantTurn(v.srv, v.mgrB, uuid.NewString(), yours)
}

func TestTurnsEnd(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name   string
		column string
		ms     int
		lost   bool
	}{
		{"seen lately", "seen", 10_000, false},
		{"not seen", "seen", 15_100, true},
		{"held for a while", "since", 110_000, false},
		{"held too long", "since", 120_100, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			v := newUploadVault(t)
			a, b := uuid.NewString(), uuid.NewString()
			v.wantTurn(v.srv, v.mgrA, a, yours)
			v.ago(a, c.column, c.ms)
			v.wantTurn(v.srv, v.ed, b, map[bool]drive.VaultTurn{true: yours, false: ahead(1)}[c.lost])
			v.wantTurn(v.srv, v.mgrA, a, map[bool]drive.VaultTurn{true: ahead(1), false: yours}[c.lost])
		})
	}
	t.Run("a page that stopped waiting", func(t *testing.T) {
		t.Parallel()
		v := newUploadVault(t)
		a, b, c := uuid.NewString(), uuid.NewString(), uuid.NewString()
		v.wantTurn(v.srv, v.mgrA, a, yours)
		v.wantTurn(v.srv, v.ed, b, ahead(1))
		v.ago(b, "asked", 1)
		v.wantTurn(v.srv, v.mgrB, c, ahead(2))
		v.ago(b, "seen", 3_100)
		v.wantTurn(v.srv, v.mgrB, c, ahead(1))
		v.call(v.mgrA, "DELETE", v.turnPath(a), nil, 204)
		v.wantTurn(v.srv, v.mgrB, c, yours)
	})
}

// What a closed page left in a vault nobody saves in any more is not kept for good.
func TestTurnsLeftBehindAreRemoved(t *testing.T) {
	t.Parallel()
	v := newUploadVault(t)
	old, recent := uuid.NewString(), uuid.NewString()
	v.wantTurn(v.srv, v.mgrA, old, yours)
	v.wantTurn(v.srv, v.ed, recent, ahead(1))
	v.ago(old, "seen", 16*60*1000)
	v.ago(recent, "seen", 14*60*1000)
	if err := v.st.Drive().PruneVaultIntents(t.Context(), time.Now()); err != nil {
		t.Fatal(err)
	}
	if n := v.count(`SELECT COUNT(*) FROM drive_vault_turns WHERE turn_id=?`, recent); n != 1 || v.count(`SELECT COUNT(*) FROM drive_vault_turns`) != 1 {
		t.Fatal("not only the old one was removed")
	}
}

// With another device's number and nobody else in the line, somebody still comes first.
func TestAnotherDevicesNumberIsNeverNobody(t *testing.T) {
	t.Parallel()
	v := newUploadVault(t)
	a := uuid.NewString()
	v.wantTurn(v.srv, v.mgrA, a, yours)
	v.wantTurn(v.srv, v.ed, a, ahead(1))
	v.call(v.mgrA, "DELETE", v.turnPath(a), nil, 204)
	v.wantTurn(v.srv, v.ed, a, yours)
}

// Turns end while others are taken, on two servers: each request gets its answer, never "nobody
// comes first" without the turn.
func TestTurnsEndWhileOthersAreTaken(t *testing.T) {
	t.Parallel()
	v := newUploadVault(t)
	srvs := []*api.Server{v.srv, api.NewServer(v.cfg, v.st)}
	var all sync.WaitGroup
	for i, d := range []*signer{v.mgrA, v.mgrB, v.ed, v.mgrA, v.mgrB, v.ed} {
		all.Add(1)
		go func() {
			defer all.Done()
			for range 8 {
				turn := v.turnPath(uuid.NewString())
				var got drive.VaultTurn
				w := serve(srvs[i%2], d.request("PUT", turn, nil))
				if err := json.Unmarshal(w.Body.Bytes(), &got); w.Code != 200 || err != nil || got.Yours != (got.Ahead == 0) {
					t.Errorf("turn: %d %s", w.Code, w.Body)
				}
				if w := serve(srvs[(i+1)%2], d.request("DELETE", turn, nil)); w.Code != 204 {
					t.Errorf("end: %d %s", w.Code, w.Body)
				}
			}
		}()
	}
	all.Wait()
	if n := v.count(`SELECT COUNT(*) FROM drive_vault_turns`); n != 0 {
		t.Fatalf("%d turns left", n)
	}
}

// A turn is asked for by whoever may write, and no write asks for one.
func TestATurnGivesNoRight(t *testing.T) {
	t.Parallel()
	v := newUploadVault(t)
	turn := uuid.NewString()
	v.call(v.mgrA, "PUT", v.turnPath("mine"), nil, 400)
	v.call(v.mgrA, "PUT", "/api/vaults/"+uuid.NewString()+"/turns/"+turn, nil, 404)
	outsider := linkSigned(t, v.srv, loginAs(t, v.srv, v.st, "upnone", "user"), api.DeviceOriginForTest(v.srv))
	v.call(outsider, "PUT", v.turnPath(turn), nil, 404)
	v.call(outsider, "DELETE", v.turnPath(turn), nil, 404)

	v.wantTurn(v.srv, v.mgrA, turn, yours)
	v.post(v.ed, v.op("usr_upzed", v.edKey, vault.Deletion{Action: vault.Create, Kind: vault.FolderItem}, uuid.NewString()), 204)

	v.demote()
	if w := serve(v.srv, v.ed.request("PUT", v.turnPath(uuid.NewString()), nil)); w.Code < 400 {
		t.Fatalf("a reader got a turn: %d %s", w.Code, w.Body)
	}
	if n := v.count(`SELECT COUNT(*) FROM drive_vault_turns`); n != 1 {
		t.Fatalf("%d turns", n)
	}
}

func TestOneDeviceHasFewTurns(t *testing.T) {
	t.Parallel()
	v := newUploadVault(t)
	mine := make([]string, 9)
	for i := range mine {
		mine[i] = uuid.NewString()
		if got := v.turn(v.srv, v.mgrA, mine[i]); got.Yours != (i == 0) {
			t.Fatalf("turn %d: %+v", i, got)
		}
	}
	if n := v.count(`SELECT COUNT(*) FROM drive_vault_turns`); n != 8 {
		t.Fatalf("%d turns", n)
	}
	v.wantTurn(v.srv, v.mgrA, mine[0], yours) // what it has it keeps
	v.wantTurn(v.srv, v.ed, uuid.NewString(), ahead(8))
}

// Everybody asks at once, on two servers: never more than one has the turn, also when nobody had
// asked before, and each gets it.
func TestOneTurnAtATimeAcrossReplicas(t *testing.T) {
	t.Parallel()
	v := newUploadVault(t)
	srvs := []*api.Server{v.srv, api.NewServer(v.cfg, v.st)}
	type page struct {
		d    *signer
		turn string
	}
	// askOnce sends every page's request at once and returns whose turn it is, -1 for nobody's.
	askOnce := func(pages []page) int {
		t.Helper()
		requests := make([]*http.Request, len(pages))
		for i, p := range pages {
			requests[i] = p.d.request("PUT", v.turnPath(p.turn), nil)
		}
		got := make([]drive.VaultTurn, len(pages))
		var wg sync.WaitGroup
		for i, r := range requests {
			wg.Go(func() {
				w := serve(srvs[i%2], r)
				if err := json.Unmarshal(w.Body.Bytes(), &got[i]); err != nil || w.Code != 200 {
					t.Errorf("%d %s", w.Code, w.Body)
				}
			})
		}
		wg.Wait()
		has := -1
		for i, g := range got {
			if g.Yours && has >= 0 || !g.Yours && g.Ahead == 0 {
				t.Fatalf("%+v", got)
			}
			if g.Yours {
				has = i
			}
		}
		if t.Failed() {
			t.FailNow()
		}
		return has
	}
	// ask does it again when it was nobody's: on a slow machine the first in the line may not have asked
	// for so long that it lost its place, and starts again at the back, after others were told to wait for it.
	ask := func(pages []page) int {
		t.Helper()
		for range 10 {
			if has := askOnce(pages); has >= 0 {
				return has
			}
		}
		t.Fatal("nobody's turn, however often they ask")
		return -1
	}
	var pages []page
	for round := range 10 {
		pages = nil
		for i := range 12 {
			pages = append(pages, page{[]*signer{v.mgrA, v.mgrB, v.ed}[i%3], uuid.NewString()})
		}
		ask(pages)
		if round < 9 {
			if _, err := testdb.Open(t, v.cfg.Database).ExecContext(t.Context(), `DELETE FROM drive_vault_turns`); err != nil {
				t.Fatal(err)
			}
		}
	}
	for len(pages) > 0 {
		has := ask(pages)
		v.call(pages[has].d, "DELETE", v.turnPath(pages[has].turn), nil, 204)
		pages = append(pages[:has], pages[has+1:]...)
	}
}
