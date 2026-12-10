package weaviate

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/suberahq/rida/internal/driver"
)

func TestImport(t *testing.T) {
	c := open(t)
	ctx := context.Background()
	editCollection(t, c)
	o := driver.Object{Schema: Collections, Name: "RidaEdit", Kind: driver.KindTable}
	newID := "00000000-0000-4000-8000-e00000000010"
	in := driver.ImportRows{
		Columns: []string{"_id", "title", "words", "tags", "writtenBy"},
		Rows: [][]*string{
			{nil, ptr("Batch one"), ptr("10"), ptr(`["x"]`), ptr(ann)},
			{nil, ptr("Batch two"), nil, nil, nil},
			{ptr(newID), ptr("With an id"), ptr("30"), nil, nil},
			{ptr(newID), ptr("Same id"), nil, nil, nil},         // repeats row 2
			{ptr(editA), ptr("First, imported"), nil, nil, nil}, // already there
			{nil, ptr("Bad"), ptr("many"), nil, nil},            // not a number
			{ptr("nope"), ptr("Bad id"), nil, nil, nil},         // not a UUID
		},
		OnMatch: driver.ImportSkip,
	}
	ch, err := c.CheckImport(ctx, o, in)
	if err != nil {
		t.Fatal(err)
	}
	var probs []string
	for _, p := range ch.Problems {
		probs = append(probs, fmt.Sprintf("%d %s", p.Change, p.Column))
	}
	if strings.Join(probs, ",") != "5 words,6 _id" {
		t.Errorf("problems %v", ch.Problems)
	}
	if fmt.Sprint(ch.Match) != "[_id]" || ch.Duplicates[3] != 2 || ch.Existing[4] != "_id "+editA {
		t.Errorf("dup %v existing %v", ch.Duplicates, ch.Existing)
	}
	if len(ch.Preview) != 3 || *ch.Preview[0][4] != ann || *ch.Preview[0][3] != `["x"]` {
		t.Errorf("preview %v", ch.Preview)
	}

	res, err := c.ApplyImport(ctx, o, in, driver.ImportOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(res.Added) != "[2 0 1]" || len(res.Updated) != 0 {
		t.Errorf("added %v updated %v", res.Added, res.Updated)
	}
	grid := gridRows(t, c)
	if len(grid) != 5 || *grid[newID]["words"] != "30" {
		t.Fatalf("%d objects: %v", len(grid), grid[newID])
	}

	// An update, then both undone.
	up := driver.ImportRows{Columns: []string{"_id", "words"}, OnMatch: driver.ImportUpdate,
		Rows: [][]*string{{ptr(editA), ptr("999")}}}
	res2, err := c.ApplyImport(ctx, o, up, driver.ImportOptions{})
	if err != nil || fmt.Sprint(res2.Updated) != "[0]" {
		t.Fatalf("update %+v %v", res2, err)
	}
	if g := gridRows(t, c); *g[editA]["words"] != "999" || *g[editA]["title"] != "First" {
		t.Errorf("updated %v", g[editA])
	}
	for _, u := range append(res2.Undo, res.Undo...) {
		run(t, c, u)
	}
	after := gridRows(t, c)
	if len(after) != 2 || *after[editA]["words"] != "120" {
		t.Errorf("after undo %d objects, A %v", len(after), after[editA])
	}
	if a, _ := c.get(ctx, "RidaEdit", "", editA); a == nil || string(a.Vector) != "[0.25,0.5,1]" {
		t.Errorf("undo lost the vector: %v", a)
	}

	stop := up
	stop.OnMatch = driver.ImportStop
	if _, err := c.ApplyImport(ctx, o, stop, driver.ImportOptions{}); !errors.Is(err, driver.ErrImportMatches) {
		t.Errorf("stop: %v", err)
	}
	if _, err := c.CheckImport(ctx, o, driver.ImportRows{Columns: []string{"nothing"}, Rows: [][]*string{{ptr("x")}}}); err == nil {
		t.Error("an unknown property was accepted")
	}
	if _, err := c.CheckImport(ctx, driver.Object{Name: "Note", Kind: driver.KindTable}, in); err == nil || !strings.Contains(err.Error(), "tenant") {
		t.Errorf("tenants: %v", err)
	}
}
