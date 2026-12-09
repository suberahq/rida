package store

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"
)

func TestChats(t *testing.T) {
	c := NewChats(t.TempDir(), 3)
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	for i := 1; i <= 5; i++ {
		if err := c.Save("conn-1", Chat{ID: fmt.Sprintf("chat-%d", i), Title: fmt.Sprint(i), Updated: at.Add(time.Duration(i) * time.Hour), Items: json.RawMessage(`[]`)}); err != nil {
			t.Fatal(err)
		}
	}
	list, err := c.List("conn-1")
	if err != nil || len(list) != 3 || list[0].ID != "chat-5" || list[2].ID != "chat-3" {
		t.Fatalf("%+v %v", list, err)
	}
	if _, err := c.Get("conn-1", "chat-1"); err != ErrNoChat {
		t.Errorf("the oldest stayed: %v", err)
	}
	if got, err := c.Get("conn-1", "chat-4"); err != nil || got.Title != "4" {
		t.Errorf("%+v %v", got, err)
	}
	if list, _ := c.List("conn-2"); len(list) != 0 {
		t.Errorf("another connection: %+v", list)
	}
	if err := c.Save("conn-1", Chat{ID: "../x"}); err == nil {
		t.Error("saved outside the folder")
	}
	if err := c.DeleteConnection("conn-1"); err != nil {
		t.Fatal(err)
	}
	if list, _ := c.List("conn-1"); len(list) != 0 {
		t.Errorf("after deleting the connection: %+v", list)
	}
}
