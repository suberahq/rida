package main

import (
	"encoding/json"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/suberahq/rida/internal/ai"
	"github.com/suberahq/rida/internal/store"
)

// Ask Rida keeps its chats, a file each in the connection's folder, so
// they can be read again and carried on. Rows that steps read are not
// kept, as history keeps statements and never values.

// keep writes a chat once it has a question in it. A chat on a connection
// that is not saved is not kept, nor one deleted while it worked.
func (s *AskService) keep(c *chat) {
	if s.kept == nil {
		return
	}
	s.mu.Lock()
	if c.connID == "" || c.state.Busy || !asked(c.state.Items) || s.chats[c.state.ID] != c {
		s.mu.Unlock()
		return
	}
	st := cloneState(c.state)
	started := c.started
	s.mu.Unlock()
	items := make([]ChatItem, len(st.Items))
	for i, it := range st.Items {
		it.Rows = nil
		items[i] = it
	}
	data, err := json.Marshal(items)
	if err == nil {
		err = s.kept.Save(c.connID, store.Chat{
			ID: st.ID, Title: chatTitle(items), Started: started, Updated: time.Now().UTC(),
			Provider: st.Provider, Model: st.Model, Items: data,
		})
	}
	if err != nil && s.log != nil {
		s.log.Warn("keeping the chat failed", "err", err)
	}
}

func asked(items []ChatItem) bool {
	for _, it := range items {
		if it.Kind == ItemUser {
			return true
		}
	}
	return false
}

// chatTitle is a chat's first question, on one line and cut short.
func chatTitle(items []ChatItem) string {
	for _, it := range items {
		if it.Kind != ItemUser {
			continue
		}
		t := strings.Join(strings.Fields(it.Text), " ")
		if utf8.RuneCountInString(t) > 80 {
			r := []rune(t)
			t = strings.TrimSpace(string(r[:79])) + "…"
		}
		return t
	}
	return "Chat"
}

// Chats lists the chats kept for the session's connection, the latest
// first.
func (s *AskService) Chats(sessionID string) ([]store.ChatInfo, error) {
	conn, ok := s.history.connection(sessionID)
	if s.kept == nil || !ok || conn.ID == "" {
		return []store.ChatInfo{}, nil
	}
	return s.kept.List(conn.ID)
}

// Open carries on a kept chat: it is shown as it was, and the model is
// told what was said and what ran, without the rows.
func (s *AskService) Open(sessionID, chatID string) (ChatState, error) {
	s.mu.Lock()
	if c, ok := s.chats[chatID]; ok && c.state.SessionID == sessionID {
		c.ending, c.touched = false, time.Now()
		st := cloneState(c.state)
		s.mu.Unlock()
		return st, nil
	}
	s.mu.Unlock()
	conn, ok := s.history.connection(sessionID)
	if s.kept == nil || !ok || conn.ID == "" {
		return ChatState{}, store.ErrNoChat
	}
	kept, err := s.kept.Get(conn.ID, chatID)
	if err != nil {
		return ChatState{}, err
	}
	var items []ChatItem
	if err := json.Unmarshal(kept.Items, &items); err != nil {
		return ChatState{}, errors.New("this chat could not be read")
	}
	c, err := s.newChat(sessionID)
	if err != nil {
		return ChatState{}, err
	}
	for i := range items {
		if items[i].State == AskStepRunning {
			items[i].State, items[i].Detail = AskStepFailed, "Stopped before it finished."
		}
	}
	c.state.ID, c.state.Items, c.started, c.touched = kept.ID, items, kept.Started, time.Now()
	c.history = historyOf(items)
	s.mu.Lock()
	s.chats[c.state.ID] = c
	st := cloneState(c.state)
	s.mu.Unlock()
	return st, nil
}

// DeleteChat forgets a kept chat, and ends it if it is open.
func (s *AskService) DeleteChat(sessionID, chatID string) error {
	s.drop(chatID)
	conn, ok := s.history.connection(sessionID)
	if s.kept == nil || !ok || conn.ID == "" {
		return nil
	}
	return s.kept.Delete(conn.ID, chatID)
}

// historyOf is what a model is told of a kept chat: the questions, the
// answers, and in place of the tools' results, what each step ran and how
// it went. Turns alternate, starting with the user's and ending with the
// model's.
func historyOf(items []ChatItem) []ai.Message {
	var out []ai.Message
	say := func(role ai.Role, text string) {
		text = strings.TrimSpace(text)
		if text == "" {
			return
		}
		if n := len(out); n > 0 && out[n-1].Role == role {
			out[n-1].Text += "\n\n" + text
			return
		}
		if len(out) == 0 && role != ai.RoleUser {
			return
		}
		out = append(out, ai.Message{Role: role, Text: text})
	}
	for _, it := range items {
		switch it.Kind {
		case ItemUser:
			say(ai.RoleUser, it.Text)
		case ItemAssistant:
			say(ai.RoleAssistant, it.Text)
		case ItemStep:
			if it.SQL != "" {
				say(ai.RoleAssistant, "(I ran, read-only: "+it.SQL+" — "+it.Detail+". Its rows were not kept; run it again to see them.)")
			}
		case ItemProposal:
			say(ai.RoleAssistant, "(I proposed this change for the user to review: "+it.SQL+")")
		case ItemSavedQuery:
			if it.Draft != nil {
				say(ai.RoleAssistant, "(I wrote the saved query "+it.Draft.Name+": "+it.SQL+")")
			}
		case ItemBoard:
			if it.Board != nil {
				say(ai.RoleAssistant, "(I laid out the board "+it.Board.Name+".)")
			}
		}
	}
	if n := len(out); n > 0 && out[n-1].Role == ai.RoleUser {
		out = append(out, ai.Message{Role: ai.RoleAssistant, Text: "(No answer to this was kept.)"})
	}
	return out
}
