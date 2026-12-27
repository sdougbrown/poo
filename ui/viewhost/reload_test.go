package viewhost

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/ui/viewhost/plugin"
)

func TestReloadKeepsWorkingPluginsUntilReplacementRenders(t *testing.T) {
	dir := t.TempDir()
	write := func(src string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, "counter.star"), []byte(src), 0600); err != nil {
			t.Fatal(err)
		}
	}
	load := func() *plugin.Set { return plugin.Load(dir, plugin.WithReserved(ReloadSlash)) }
	const source = `plugin(name="counter",state={"n":0})
def inc(self,ui,args): self.n += 1
def show(self,ui): return line([seg("old:"+str(self.n))])
intent("inc",inc)
slot("footer.left",show)
`
	write(source)
	state := idleState()
	activeRun(&state)
	th := newTestHost(t, Options{Plugins: load(), ReloadPlugins: load}, state)
	snapshot := th.open()
	var reload string
	for _, entry := range snapshot.Palette {
		if entry.Slash == "/reload" {
			reload = entry.Intent
		}
	}
	if reload == "" {
		t.Fatal("no /reload in the view")
	}
	if _, err := th.intent("plugin.counter.inc", "{}"); err != nil {
		t.Fatal(err)
	}
	for _, broken := range []string{"invalid (", source + `slash("/reload","other")`, strings.Replace(source, `str(self.n)`, `fail("bad render")`, 1)} {
		write(broken)
		if _, err := th.intent(reload, "{}"); err == nil || !strings.Contains(err.Message, "counter.star") {
			t.Fatalf("missing file diagnostic: %v", err)
		}
		if got := slotText(th.open().Slots["footer.left"]); got != "old:1" {
			t.Fatalf("lost working state: %q", got)
		}
	}
	write(strings.Replace(strings.Replace(source, "old:", "new:", 1), `intent("inc"`, `intent("add"`, 1))
	if _, err := th.intent(reload, "{}"); err != nil {
		t.Fatal(err)
	}
	updates := th.conn.updates()
	if len(updates) == 0 {
		t.Fatal("no update")
	}
	last := updates[len(updates)-1]
	if !last.Full || slotText(last.Slots["footer.left"]) != "new:0" || stateOf(t, last.State).Run.ID != "run1" {
		t.Fatal("expected fresh UI on the active run")
	}
	if _, err := th.intent("plugin.counter.inc", "{}"); err == nil {
		t.Fatal("old intent still runs")
	}
	if _, err := th.intent("plugin.counter.add", "{}"); err != nil {
		t.Fatal(err)
	}
}
