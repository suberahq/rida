package weaviate

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/suberahq/rida/internal/driver"
)

// nearRows reads sel as the grid does, returning each row's _id and
// _distance.
func nearRows(t *testing.T, c *wvConn, sel driver.Select) ([][2]string, error) {
	t.Helper()
	q, args, err := dialect{}.SelectRows(sel)
	if err != nil {
		return nil, err
	}
	cols, rows, _, err := c.QueryReadOnly(context.Background(), q, args, 100, 5*time.Second)
	if err != nil {
		return nil, err
	}
	id, dist := -1, -1
	for i, col := range cols {
		switch col.Name {
		case "_id":
			id = i
		case "_distance":
			dist = i
		}
	}
	if id < 0 || dist < 0 {
		t.Fatalf("columns %+v", cols)
	}
	var out [][2]string
	for _, r := range rows {
		out = append(out, [2]string{*r[id], *r[dist]})
	}
	return out, nil
}

func TestSearchByMeaning(t *testing.T) {
	c := open(t)
	first := "00000000-0000-4000-8000-000000000001"
	// Sorting is left out: the nearest come first, the object itself
	// at no distance.
	got, err := nearRows(t, c, driver.Select{Name: "Article", Columns: []string{"_id", "title"}, Limit: 5,
		Sort: []driver.SortKey{{Column: "title"}}, OrderBy: []string{"_id"}, Near: &driver.Near{Key: first}})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 5 || got[0] != [2]string{first, "0"} || got[1][1] == "0" {
		t.Errorf("near %v", got)
	}
	// Filters still pick the rows; every column is read when none are named.
	got, err = nearRows(t, c, driver.Select{Name: "Article", Limit: 100, Near: &driver.Near{Key: first},
		Filters: []driver.Filter{{Column: "words", Op: driver.OpGt, Value: "1000"}}})
	if err != nil || len(got) == 0 {
		t.Fatalf("filtered: %v %v", got, err)
	}
	// A tenant's objects.
	got, err = nearRows(t, c, driver.Select{Name: "Note/acme", Limit: 3, Near: &driver.Near{Key: "00000000-0000-4000-8000-b00000000001"}})
	if err != nil || len(got) != 3 {
		t.Errorf("tenant: %v %v", got, err)
	}
	// Without a vectorizer, text cannot be searched, and that is said
	// plainly.
	if _, err := nearRows(t, c, driver.Select{Name: "Article", Limit: 3, Near: &driver.Near{Text: "wolves"}}); !errors.Is(err, errNoVectorizer) {
		t.Errorf("text: %v", err)
	}
	if _, _, err := (dialect{}).SelectRows(driver.Select{Name: "Article", Near: &driver.Near{}}); !errors.Is(err, driver.ErrBadFilter) {
		t.Errorf("empty: %v", err)
	}
}

func TestSearchByMeaningNamedVectors(t *testing.T) {
	c := open(t)
	ctx := context.Background()
	_, _ = c.Query(ctx, "DELETE /v1/schema/RidaNear")
	t.Cleanup(func() { _, _ = c.Query(context.Background(), "DELETE /v1/schema/RidaNear") })
	run(t, c, `POST /v1/schema {"class": "RidaNear", "properties": [{"name": "title", "dataType": ["text"]}],
 "vectorConfig": {"body": {"vectorizer": {"none": {}}, "vectorIndexType": "hnsw"}, "title": {"vectorizer": {"none": {}}, "vectorIndexType": "flat"}}}`)
	for i, v := range []string{"[1, 0]", "[0.9, 0.1]", "[0, 1]"} {
		run(t, c, `POST /v1/objects {"class": "RidaNear", "id": "00000000-0000-4000-8000-f0000000000`+string(rune('1'+i))+`",
 "properties": {"title": "t"}, "vectors": {"body": `+v+`, "title": [0, 1]}}`)
	}
	got, err := nearRows(t, c, driver.Select{Name: "RidaNear", Limit: 3, Near: &driver.Near{Key: "00000000-0000-4000-8000-f00000000001"}})
	if err != nil {
		t.Fatal(err)
	}
	// "body" comes first by name, and orders them 1, 2, 3.
	if len(got) != 3 || !strings.HasSuffix(got[1][0], "2") || !strings.HasSuffix(got[2][0], "3") {
		t.Errorf("named %v", got)
	}
	if _, err := nearRows(t, c, driver.Select{Name: "RidaNear", Limit: 3, Near: &driver.Near{Text: "x"}}); !errors.Is(err, errNoVectorizer) {
		t.Errorf("text: %v", err)
	}
}
