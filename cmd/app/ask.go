package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/suberahq/rida/internal/ai"
	"github.com/suberahq/rida/internal/core"
	"github.com/suberahq/rida/internal/driver"
	"github.com/suberahq/rida/internal/policy"
	"github.com/suberahq/rida/internal/store"
)

// EventAskChat carries a chat's state each time it changes.
const EventAskChat = "ask:chat"

// Limits on one task and on what goes to the model.
const (
	maxSteps        = 12
	maxReadRows     = 200
	rowsForModel    = 50
	rowsForUser     = 50
	maxCellForModel = 200
	readTimeout     = 10 * time.Second
	chatTimeout     = 3 * time.Minute
)

// ChatItemKind is what a line of a chat is.
type ChatItemKind string

const (
	ItemUser      ChatItemKind = "user"
	ItemAssistant ChatItemKind = "assistant"
	ItemStep      ChatItemKind = "step"
	ItemProposal  ChatItemKind = "proposal"
	// ItemSavedQuery is a saved query the model wrote, for the user to save.
	ItemSavedQuery ChatItemKind = "saved-query"
	// ItemBoard is a board the model laid out, for the user to create.
	ItemBoard ChatItemKind = "board"
	ItemError ChatItemKind = "error"
)

// StepState is how a tool step went.
type AskStepState string

const (
	AskStepRunning AskStepState = "running"
	AskStepDone    AskStepState = "done"
	AskStepFailed  AskStepState = "failed"
)

// ChatItem is one line of a chat.
type ChatItem struct {
	Kind ChatItemKind `json:"kind"`
	Text string       `json:"text"`
	// A step: the tool, what it was asked, how it went.
	Tool    string       `json:"tool"`
	Summary string       `json:"summary"`
	State   AskStepState `json:"state"`
	Detail  string       `json:"detail"`
	SQL     string       `json:"sql"`
	// Rows a step read, as the user sees them; masking applies only to
	// what goes to the model.
	Columns []string    `json:"columns"`
	Rows    [][]*string `json:"rows"`
	// A proposal: whether its plan checked out, or was not planned at all.
	Checked     bool   `json:"checked"`
	Unchecked   bool   `json:"unchecked"`
	CheckDetail string `json:"checkDetail"`
	// PolicyNote says what the connection's policy does with a proposed
	// change; PolicyBlocked is true when it refuses it.
	PolicyNote    string `json:"policyNote"`
	PolicyBlocked bool   `json:"policyBlocked"`
	// A saved query the model wrote; its SQL is SQL.
	Draft *SavedDraft `json:"draft"`
	// A board the model laid out.
	Board *BoardDraft `json:"board"`
}

// BoardDraft is a board the model laid out. It and the saved queries its
// tiles need are files only once the user creates it.
type BoardDraft struct {
	Name           string `json:"name"`
	RefreshMinutes int    `json:"refreshMinutes"`
	// Folder is where the tiles' new saved queries go.
	Folder string           `json:"folder"`
	Tiles  []BoardDraftTile `json:"tiles"`
	// Path is the board's file, once the user has created it.
	Path string `json:"path"`
}

// BoardDraftTile is a tile of a BoardDraft: a saved query the user has,
// or SQL saved as a new one when the board is created.
type BoardDraftTile struct {
	Title       string `json:"title"`
	Description string `json:"description"`
	// Query is the saved query it shows: one the user has, or the one
	// saved from SQL when the board was created.
	Query string `json:"query"`
	SQL   string `json:"sql"`
	// Checked says the database planned SQL without errors.
	Checked     bool           `json:"checked"`
	CheckDetail string         `json:"checkDetail"`
	Show        store.TileShow `json:"show"`
	Size        store.TileSize `json:"size"`
	Prefix      string         `json:"prefix"`
	Suffix      string         `json:"suffix"`
	// LowerIsBetter shows a fall as good news.
	LowerIsBetter bool `json:"lowerIsBetter"`
}

// SavedDraft is a saved query the model wrote. It is a file only once the
// user saves it.
type SavedDraft struct {
	Name        string             `json:"name"`
	Description string             `json:"description"`
	Tags        []string           `json:"tags"`
	Folder      string             `json:"folder"`
	Params      []store.SavedParam `json:"params"`
	// ReplacePath is the saved query it replaces, or "" for a new one.
	ReplacePath string `json:"replacePath"`
	// Writes says the statement changes data or schema when run.
	Writes bool `json:"writes"`
	// SavedPath is where the user saved it, once they have.
	SavedPath string `json:"savedPath"`
}

// ChatState is a chat as the panel shows it.
type ChatState struct {
	ID        string     `json:"id"`
	SessionID string     `json:"sessionId"`
	Provider  string     `json:"provider"`
	Model     string     `json:"model"`
	Local     bool       `json:"local"`
	Items     []ChatItem `json:"items"`
	Busy      bool       `json:"busy"`
	// Context says what the model may see: the tables it described, and
	// whether row values go to it.
	Context string   `json:"context"`
	Usage   ai.Usage `json:"usage"`
}

// SentPart is one part of the last request, with its size.
type SentPart struct {
	Label  string `json:"label"`
	Tokens int    `json:"tokens"`
}

// SentRequest is what the last request to a model contained.
type SentRequest struct {
	At       time.Time  `json:"at"`
	Provider string     `json:"provider"`
	Parts    []SentPart `json:"parts"`
	// RowValues says whether rows went, in words.
	RowValues string `json:"rowValues"`
	// Text is the request as sent, in readable form.
	Text string `json:"text"`
}

type chat struct {
	state    ChatState
	history  []ai.Message
	cancel   context.CancelFunc
	client   ai.Client
	provider store.AIProvider
	rows     bool // row values may go to the model
	masks    []maskRule
	keys     bool
	recent   []string
	tables   []string // described so far, for Context
	system   string
	// engine names the database engine to the model, such as MySQL.
	engine string
	// note says how the engine's statements are written, when not in SQL.
	note     string
	sentInit bool
	queries  bool // saved queries' SQL may go to the model
	// notes are the connection's reviewed semantic notes, also written
	// into system as notesText.
	notes     store.Notes
	notesText string
	connID    string
	// started is when the chat began, as it is kept.
	started time.Time
	// touched is when the chat was last started, opened or asked, to
	// find the one the panel shows when it opens again.
	touched time.Time
	// ending is set when the chat was ended while it worked: it finishes,
	// is kept, and is then forgotten.
	ending bool
	// env is the connection's environment, in words.
	env string
}

// AskService is Ask Rida: a model that reads the schema and runs read-only
// queries to answer, and proposes changes for the user to review. It
// never writes.
type AskService struct {
	mgr     *core.Manager
	ai      *AIService
	history *historyRecorder
	emit    func(ChatState)
	log     *slog.Logger
	masker  *masker
	saved   *store.SavedQueries
	boards  *store.Boards
	notes   *store.NotesStore
	uses    *store.TermUses
	// policies say what the connection's policy does with a proposal;
	// nil says nothing.
	policies *PolicyService
	// kept keeps chats to carry on later; nil keeps none.
	kept      *store.Chats
	mu        sync.Mutex
	chats     map[string]*chat
	lastSent  *SentRequest
	newChatID func() string
}

func newAskService(mgr *core.Manager, aiSvc *AIService, history *historyRecorder, emit func(ChatState), log *slog.Logger) *AskService {
	n := 0
	return &AskService{
		mgr: mgr, ai: aiSvc, history: history, emit: emit, log: log, chats: map[string]*chat{}, masker: newMasker(),
		newChatID: func() string { n++; return fmt.Sprintf("chat-%d-%d", time.Now().UnixNano(), n) },
	}
}

// ErrNoProvider is returned when no provider may be used for a connection.
var ErrNoProvider = errors.New("add a model provider in Settings → AI to use Ask Rida")

// ErrProductionLocalOnly is returned for a production connection when only
// cloud providers are set up and production is kept to local ones.
var ErrProductionLocalOnly = errors.New("production connections use only models on this computer; add Ollama, or allow any provider for production in Settings → AI")

// Start opens a chat about a session's database.
func (s *AskService) Start(sessionID string) (ChatState, error) {
	c, err := s.newChat(sessionID)
	if err != nil {
		return ChatState{}, err
	}
	c.state.ID = s.newChatID()
	s.mu.Lock()
	c.touched = time.Now()
	s.chats[c.state.ID] = c
	s.mu.Unlock()
	return c.state, nil
}

// newChat sets a conversation up on the session's connection: the provider
// its environment allows, what may be shared, and the team's notes.
func (s *AskService) newChat(sessionID string) (*chat, error) {
	settings, err := s.ai.file.Load()
	if err != nil {
		return nil, err
	}
	conn, known := s.history.connection(sessionID)
	production := !known || conn.Environment == store.EnvProduction
	p, err := pickProvider(settings, production)
	if err != nil {
		return nil, err
	}
	client, local, err := s.ai.client(p)
	if err != nil {
		return nil, err
	}
	c := &chat{
		client: client, provider: p, started: time.Now().UTC(),
		rows:    local || settings.Context.RowsToCloud,
		masks:   maskRules(settings),
		keys:    settings.Context.Keys,
		queries: settings.Context.RecentQueries,
	}
	if settings.Context.RecentQueries {
		c.recent = s.history.recentSQL(sessionID, 5)
	}
	env := "an unknown environment"
	if known {
		env = string(conn.Environment)
	}
	c.env = env
	if known {
		c.connID = conn.ID
	}
	c.engine = engineLabel(conn.Driver)
	c.note = engineNote(conn.Driver)
	c.system = systemPrompt(env, c.engine) + c.note
	if known && s.notes != nil {
		// Notes that cannot be read are left out; the notes page says why.
		if n, err := s.notes.Load(conn.Name); err == nil {
			c.notes = n.Reviewed()
			c.notesText = notesText(c.notes)
			if c.notesText != "" {
				c.system += "\n\nThe team's semantic notes on this database:\n\n" + c.notesText
			}
		}
	}
	c.state = ChatState{SessionID: sessionID, Provider: p.Name, Model: p.Model, Local: local, Items: []ChatItem{}}
	c.state.Context = c.contextLine()
	return c, nil
}

// pickProvider is the provider Ask Rida uses: the chosen one, or the first;
// on production, a local one unless any is allowed.
func pickProvider(s store.AISettings, production bool) (store.AIProvider, error) {
	if len(s.Providers) == 0 {
		return store.AIProvider{}, ErrNoProvider
	}
	chosen := s.Providers[0]
	if p, ok := s.Provider(s.AskProvider); ok {
		chosen = p
	}
	if !production || s.ProductionAnyProvider || isLocalProvider(chosen) {
		return chosen, nil
	}
	for _, p := range s.Providers {
		if isLocalProvider(p) {
			return p, nil
		}
	}
	return store.AIProvider{}, ErrProductionLocalOnly
}

// Send adds the user's message and lets the model work on it. focus names
// the table open in Rida, if any. Progress arrives as EventAskChat.
func (s *AskService) Send(chatID, text, focus string) error {
	text = strings.TrimSpace(text)
	if text == "" {
		return errors.New("write a question first")
	}
	s.mu.Lock()
	c, ok := s.chats[chatID]
	if !ok {
		s.mu.Unlock()
		return errors.New("this chat has ended; start a new one")
	}
	if c.state.Busy {
		s.mu.Unlock()
		return errors.New("Ask Rida is still working on the last message")
	}
	c.state.Items = append(c.state.Items, ChatItem{Kind: ItemUser, Text: text})
	c.state.Busy = true
	c.ending, c.touched = false, time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), chatTimeout)
	c.cancel = cancel
	c.history = append(c.history, ai.Message{Role: ai.RoleUser, Text: c.preamble(focus) + text})
	// Terms the question uses are shown as a step, and counted for the
	// notes page; the question itself is not kept.
	if terms := matchTerms(c.notes.Terms, text); len(terms) > 0 {
		c.state.Items = append(c.state.Items, ChatItem{
			Kind: ItemStep, Tool: "terms", Summary: strings.Join(terms, ", "), State: AskStepDone, Detail: "from your notes",
		})
		if s.uses != nil {
			if err := s.uses.Add(c.connID, time.Now(), terms); err != nil && s.log != nil {
				s.log.Warn("counting term uses failed", "err", err)
			}
		}
	}
	state := c.state
	s.mu.Unlock()
	s.emit(cloneState(state))
	go s.work(ctx, c)
	return nil
}

// Stop cancels what the model is doing in a chat.
func (s *AskService) Stop(chatID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if c, ok := s.chats[chatID]; ok && c.cancel != nil {
		c.cancel()
	}
}

// End forgets a chat. One still working goes on, so its answer is kept,
// and is forgotten when it is done; Stop stops it.
func (s *AskService) End(chatID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if c, ok := s.chats[chatID]; ok {
		if c.state.Busy {
			c.ending = true
			return
		}
		delete(s.chats, chatID)
	}
}

// drop stops a chat and forgets it.
func (s *AskService) drop(chatID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if c, ok := s.chats[chatID]; ok {
		if c.cancel != nil {
			c.cancel()
		}
		delete(s.chats, chatID)
	}
}

// Current is the session's chat Ask Rida still holds, the one last
// started, opened or asked, working or not; nil when there is none. The
// panel opens on it, so a chat left while it worked shows how it went.
func (s *AskService) Current(sessionID string) *ChatState {
	s.mu.Lock()
	defer s.mu.Unlock()
	var last *chat
	for _, c := range s.chats {
		if c.state.SessionID == sessionID && !c.ending && (last == nil || c.touched.After(last.touched)) {
			last = c
		}
	}
	if last == nil {
		return nil
	}
	st := cloneState(last.state)
	return &st
}

// LastSent is what the last request to any model contained.
func (s *AskService) LastSent() (SentRequest, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.lastSent == nil {
		return SentRequest{}, false
	}
	return *s.lastSent, true
}

// MaskSample is one value of a column and what a model would see of it.
type MaskSample struct {
	// Column is the column found, as "schema.table.column".
	Column string `json:"column"`
	Type   string `json:"type"`
	// Real is a value read from the column, or nil when it has none.
	Real   *string `json:"real"`
	Masked string  `json:"masked"`
}

// maxSampleChars bounds the sample shown.
const maxSampleChars = 200

// SampleMask reads one value of column, named as in settings ("col",
// "table.col" or "schema.table.col"), in a read-only transaction, and
// masks it with mode, so the mask can be checked before it is saved.
func (s *AskService) SampleMask(ctx context.Context, sessionID, column string, mode store.MaskMode) (MaskSample, error) {
	parts := strings.Split(strings.TrimSpace(column), ".")
	if len(parts) < 2 || len(parts) > 3 {
		return MaskSample{}, errors.New("name the column as table.column")
	}
	col, table, schema := parts[len(parts)-1], parts[len(parts)-2], ""
	if len(parts) == 3 {
		schema = parts[0]
	}
	objs, err := s.mgr.Objects(ctx, sessionID)
	if err != nil {
		return MaskSample{}, err
	}
	for _, o := range objs {
		if o.Kind != driver.KindTable && o.Kind != driver.KindView || !strings.EqualFold(o.Name, table) ||
			schema != "" && !strings.EqualFold(o.Schema, schema) {
			continue
		}
		cols, err := s.mgr.Columns(ctx, sessionID, o)
		if err != nil {
			return MaskSample{}, err
		}
		for _, c := range cols {
			if !strings.EqualFold(c.Name, col) {
				continue
			}
			out := MaskSample{Column: o.Schema + "." + o.Name + "." + c.Name, Type: c.Type}
			sql, args, err := s.mgr.SelectSQL(sessionID, driver.Select{
				Schema: o.Schema, Name: o.Name, Columns: []string{c.Name},
				Filters: []driver.Filter{{Column: c.Name, Op: driver.OpNotNull}}, Limit: 1,
			})
			if err != nil {
				return MaskSample{}, err
			}
			_, rows, _, err := s.mgr.QueryReadOnly(ctx, sessionID, sql, args, 1, readTimeout)
			if err != nil {
				return MaskSample{}, err
			}
			if len(rows) > 0 && len(rows[0]) > 0 && rows[0][0] != nil {
				v := *rows[0][0]
				if len(v) > maxSampleChars {
					v = v[:maxSampleChars] + "…"
				}
				out.Real = &v
				out.Masked = s.masker.Mask(*rows[0][0], column, c.Type, mode)
			}
			return out, nil
		}
		return MaskSample{}, fmt.Errorf("%s has no column %s", o.Name, col)
	}
	return MaskSample{}, fmt.Errorf("no table %s", table)
}

// SuggestMasks lists the session's columns that look personal or secret
// and are not masked yet.
func (s *AskService) SuggestMasks(ctx context.Context, sessionID string) ([]MaskSuggestion, error) {
	settings, err := s.ai.file.Load()
	if err != nil {
		return nil, err
	}
	objs, err := s.mgr.Objects(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	return suggestMasks(ctx, objs, func(o driver.Object) ([]driver.TableColumn, error) {
		return s.mgr.Columns(ctx, sessionID, o)
	}, settings.Masked), nil
}

// preamble goes before the user's first message, and names the open table.
func (c *chat) preamble(focus string) string {
	var b strings.Builder
	if !c.sentInit {
		c.sentInit = true
		if len(c.recent) > 0 {
			b.WriteString("The user's recent queries on this connection, newest first:\n")
			for _, q := range c.recent {
				b.WriteString("---\n" + strings.TrimSpace(q) + "\n")
			}
			b.WriteString("---\n\n")
		}
	}
	if focus != "" {
		fmt.Fprintf(&b, "(Open in Rida: %s)\n\n", focus)
	}
	return b.String()
}

func (c *chat) contextLine() string {
	what := "schema only"
	if c.notesText != "" {
		what = "schema and your notes only"
	}
	if c.rows {
		what = "schema and rows it reads"
		if c.notesText != "" {
			what = "schema, your notes and rows it reads"
		}
		if len(c.masks) > 0 {
			what += ", masked columns hidden"
		}
	}
	if len(c.tables) == 0 {
		return what
	}
	return strings.Join(c.tables, ", ") + " · " + what
}

func (s *AskService) work(ctx context.Context, c *chat) {
	defer func() {
		s.mu.Lock()
		c.state.Busy = false
		c.cancel = nil
		c.state.Context = c.contextLine()
		state := c.state
		s.mu.Unlock()
		// Kept before it says it is done, so the chats listed then hold it.
		s.keep(c)
		s.mu.Lock()
		if c.ending && !c.state.Busy {
			delete(s.chats, c.state.ID)
		}
		s.mu.Unlock()
		s.emit(cloneState(state))
	}()
	tools := askTools()
	for step := 0; step < maxSteps; step++ {
		req := ai.Request{System: c.system, Messages: c.history, Tools: tools}
		s.recordSent(c, req)
		resp, err := c.client.Chat(ctx, req)
		if err != nil {
			msg := err.Error()
			if ctx.Err() == context.Canceled {
				msg = "Stopped."
			} else if ctx.Err() == context.DeadlineExceeded {
				msg = "Ask Rida took too long on this and stopped."
			}
			s.add(c, ChatItem{Kind: ItemError, Text: msg})
			return
		}
		s.mu.Lock()
		c.history = append(c.history, resp.Message)
		c.state.Usage.InputTokens += resp.Usage.InputTokens
		c.state.Usage.OutputTokens += resp.Usage.OutputTokens
		s.mu.Unlock()
		if t := strings.TrimSpace(resp.Message.Text); t != "" {
			s.add(c, ChatItem{Kind: ItemAssistant, Text: t})
		}
		switch resp.Stop {
		case ai.StopRefusal:
			s.add(c, ChatItem{Kind: ItemError, Text: "The model declined to answer this."})
			return
		case ai.StopMaxTokens:
			s.add(c, ChatItem{Kind: ItemError, Text: "The answer was cut off at the model's length limit."})
			return
		}
		if len(resp.Message.ToolCalls) == 0 {
			return
		}
		results := make([]ai.ToolResult, 0, len(resp.Message.ToolCalls))
		for _, call := range resp.Message.ToolCalls {
			results = append(results, s.runTool(ctx, c, call))
		}
		s.mu.Lock()
		c.history = append(c.history, ai.Message{Role: ai.RoleUser, ToolResults: results})
		s.mu.Unlock()
	}
	s.add(c, ChatItem{Kind: ItemError, Text: fmt.Sprintf("Ask Rida stopped after %d steps. Ask it to go on if it should.", maxSteps)})
}

// add appends an item and tells the panel.
func (s *AskService) add(c *chat, it ChatItem) int {
	s.mu.Lock()
	c.state.Items = append(c.state.Items, it)
	i := len(c.state.Items) - 1
	state := c.state
	s.mu.Unlock()
	s.emit(cloneState(state))
	return i
}

// update changes an item and tells the panel.
func (s *AskService) update(c *chat, i int, f func(*ChatItem)) {
	s.mu.Lock()
	f(&c.state.Items[i])
	c.state.Context = c.contextLine()
	state := c.state
	s.mu.Unlock()
	s.emit(cloneState(state))
}

func cloneState(st ChatState) ChatState {
	st.Items = slices.Clone(st.Items)
	return st
}

func (s *AskService) runTool(ctx context.Context, c *chat, call ai.ToolCall) ai.ToolResult {
	fail := func(msg string) ai.ToolResult { return ai.ToolResult{CallID: call.ID, Content: msg, IsError: true} }
	switch call.Name {
	case "list_tables":
		i := s.add(c, ChatItem{Kind: ItemStep, Tool: call.Name, Summary: "tables and views", State: AskStepRunning})
		text, n, err := s.listTables(ctx, c.state.SessionID)
		if err != nil {
			s.update(c, i, func(it *ChatItem) { it.State, it.Detail = AskStepFailed, err.Error() })
			return fail(err.Error())
		}
		s.update(c, i, func(it *ChatItem) { it.State, it.Detail = AskStepDone, plural(n, "object") })
		return ai.ToolResult{CallID: call.ID, Content: text}

	case "describe":
		var in struct {
			Tables []string `json:"tables"`
		}
		if err := json.Unmarshal(call.Input, &in); err != nil || len(in.Tables) == 0 {
			return fail(`describe needs {"tables": ["name", ...]}`)
		}
		if len(in.Tables) > 20 {
			in.Tables = in.Tables[:20]
		}
		i := s.add(c, ChatItem{Kind: ItemStep, Tool: call.Name, Summary: strings.Join(in.Tables, ", "), State: AskStepRunning})
		text, found, err := s.describe(ctx, c, in.Tables)
		if err != nil {
			s.update(c, i, func(it *ChatItem) { it.State, it.Detail = AskStepFailed, err.Error() })
			return fail(err.Error())
		}
		s.mu.Lock()
		for _, t := range found {
			if !slices.Contains(c.tables, t) {
				c.tables = append(c.tables, t)
			}
		}
		s.mu.Unlock()
		s.update(c, i, func(it *ChatItem) { it.State, it.Detail = AskStepDone, plural(len(found), "table") })
		return ai.ToolResult{CallID: call.ID, Content: text}

	case "run_readonly":
		var in struct {
			SQL     string `json:"sql"`
			Purpose string `json:"purpose"`
		}
		if err := json.Unmarshal(call.Input, &in); err != nil || strings.TrimSpace(in.SQL) == "" {
			return fail(`run_readonly needs {"sql": "...", "purpose": "..."}`)
		}
		summary := strings.TrimSpace(in.Purpose)
		if summary == "" {
			summary = "a read-only query"
		}
		i := s.add(c, ChatItem{Kind: ItemStep, Tool: call.Name, Summary: summary, SQL: in.SQL, State: AskStepRunning})
		if err := readOnlyPolicy(in.SQL); err != nil {
			s.update(c, i, func(it *ChatItem) { it.State, it.Detail = AskStepFailed, err.Error() })
			return fail(err.Error())
		}
		started := time.Now()
		cols, rows, truncated, err := s.mgr.QueryReadOnly(ctx, c.state.SessionID, in.SQL, nil, maxReadRows, readTimeout)
		s.history.recordRun(c.state.SessionID, "Ask Rida", in.SQL, started, int64(len(rows)), err)
		if err != nil {
			msg := err.Error()
			if errors.Is(err, core.ErrBusy) {
				msg = "the connection is running another query; try again once it ends"
			}
			s.update(c, i, func(it *ChatItem) { it.State, it.Detail = AskStepFailed, msg })
			return fail(msg)
		}
		ms := time.Since(started).Milliseconds()
		names := make([]string, len(cols))
		for j, col := range cols {
			names[j] = col.Name
		}
		count := plural(len(rows), "row")
		if truncated {
			count = fmt.Sprintf("first %d rows", len(rows))
		}
		s.update(c, i, func(it *ChatItem) {
			it.State, it.Detail = AskStepDone, fmt.Sprintf("%s · %d ms", count, ms)
			it.Columns, it.Rows = names, rows[:min(len(rows), rowsForUser)]
		})
		return ai.ToolResult{CallID: call.ID, Content: resultForModel(cols, rows, truncated, c.rows, c.masks, s.masker)}

	case "propose_change":
		var in struct {
			SQL     string `json:"sql"`
			Summary string `json:"summary"`
		}
		if err := json.Unmarshal(call.Input, &in); err != nil || strings.TrimSpace(in.SQL) == "" {
			return fail(`propose_change needs {"sql": "...", "summary": "..."}`)
		}
		item := ChatItem{Kind: ItemProposal, Text: strings.TrimSpace(in.Summary), SQL: strings.TrimSpace(in.SQL)}
		check := "The database planned it without errors."
		err := plannable(in.SQL)
		if c.note != "" {
			// Only SQL is planned; other engines' statements run as written.
			err = fmt.Errorf("%s statements are not planned before they run", c.engine)
		}
		if err != nil {
			item.Unchecked, item.CheckDetail = true, err.Error()
			check = "It was not checked: " + err.Error()
		} else {
			// EXPLAIN plans the statement without running it; in a
			// read-only transaction even that cannot write.
			_, _, _, err := s.mgr.QueryReadOnly(ctx, c.state.SessionID, "EXPLAIN "+in.SQL, nil, 1000, readTimeout)
			item.Checked = err == nil
			if err != nil {
				item.CheckDetail = err.Error()
				check = "Planning it failed: " + err.Error()
			}
		}
		// Run as proposed, it follows the policy's rule for AI writes.
		s.mgr.Proposed(c.state.SessionID, in.SQL)
		if p, ok := s.policies.forSession(c.state.SessionID); ok {
			v := p.Check(s.mgr.Classify(c.state.SessionID, in.SQL), policy.ActorAI)
			switch {
			case v.Review:
				item.PolicyNote = "Runs from Review change, after you approve it (policy " + p.Name + ")"
			case v.Blocked != "":
				item.PolicyNote, item.PolicyBlocked = v.Blocked, true
				check += " The connection's policy refuses it: " + v.Blocked
			case v.Approval:
				item.PolicyNote = "Runs after a dry run and your approval (policy " + p.Name + ")"
			}
		}
		s.add(c, item)
		return ai.ToolResult{CallID: call.ID, Content: "Shown to the user to review and run themselves; it has not run. " + check}
	case "list_saved_queries":
		i := s.add(c, ChatItem{Kind: ItemStep, Tool: call.Name, Summary: "saved queries", State: AskStepRunning})
		text, n, err := s.listSaved(c)
		if err != nil {
			s.update(c, i, func(it *ChatItem) { it.State, it.Detail = AskStepFailed, err.Error() })
			return fail(err.Error())
		}
		s.update(c, i, func(it *ChatItem) { it.State, it.Detail = AskStepDone, plural(n, "saved query") })
		return ai.ToolResult{CallID: call.ID, Content: text}
	case "propose_saved_query":
		return s.proposeSaved(ctx, c, call)
	case "propose_board":
		return s.proposeBoard(ctx, c, call)
	}
	return fail("there is no tool called " + call.Name)
}

// listSaved writes the saved queries for the model: what each is called
// and takes, and its SQL when the user shares queries.
func (s *AskService) listSaved(c *chat) (string, int, error) {
	if s.saved == nil {
		return "", 0, errors.New("saved queries are not available")
	}
	list, err := queries(s.saved, s.history, c.state.SessionID).List()
	if err != nil {
		return "", 0, err
	}
	if len(list.Queries) == 0 {
		return "There are no saved queries yet.", 0, nil
	}
	var b strings.Builder
	for i, q := range list.Queries {
		if i == 100 {
			fmt.Fprintf(&b, "… and %d more\n", len(list.Queries)-i)
			break
		}
		fmt.Fprintf(&b, "%s: %s", q.Path, q.Name)
		if q.Description != "" {
			b.WriteString(" — " + q.Description)
		}
		if len(q.Tags) > 0 {
			b.WriteString(" [" + strings.Join(q.Tags, ", ") + "]")
		}
		b.WriteString("\n")
		for _, p := range withParams(q) {
			fmt.Fprintf(&b, "  :%s", p.Name)
			if p.Type != "" {
				b.WriteString(" " + p.Type)
			}
			if len(p.Choices) > 0 {
				b.WriteString(" = " + strings.Join(p.Choices, " | "))
			} else if p.Default != "" {
				b.WriteString(" = " + p.Default)
			}
			b.WriteString("\n")
		}
		if c.queries {
			b.WriteString("  ---\n  " + strings.ReplaceAll(strings.TrimSpace(q.SQL), "\n", "\n  ") + "\n  ---\n")
		}
	}
	if !c.queries {
		b.WriteString("(The user does not share query text; write new SQL from the schema.)\n")
	}
	return b.String(), len(list.Queries), nil
}

// proposeSaved checks a saved query the model wrote and shows it to the
// user to save.
func (s *AskService) proposeSaved(ctx context.Context, c *chat, call ai.ToolCall) ai.ToolResult {
	fail := func(msg string) ai.ToolResult { return ai.ToolResult{CallID: call.ID, Content: msg, IsError: true} }
	var in struct {
		Name        string             `json:"name"`
		Description string             `json:"description"`
		SQL         string             `json:"sql"`
		Tags        []string           `json:"tags"`
		Folder      string             `json:"folder"`
		Params      []store.SavedParam `json:"params"`
		Replace     string             `json:"replace"`
	}
	if err := json.Unmarshal(call.Input, &in); err != nil || strings.TrimSpace(in.SQL) == "" || strings.TrimSpace(in.Name) == "" {
		return fail(`propose_saved_query needs at least {"name": "...", "sql": "..."}`)
	}
	sql := strings.TrimSpace(in.SQL)
	params := []store.SavedParam{}
	for _, p := range in.Params {
		p.Name = strings.TrimPrefix(strings.TrimSpace(p.Name), ":")
		if !core.ValidType(p.Type) {
			return fail(fmt.Sprintf(":%s has a type Rida cannot use: %q", p.Name, p.Type))
		}
		if p.Choices == nil {
			p.Choices = []string{}
		}
		if len(p.Choices) > 0 && p.Default == "" {
			p.Default = p.Choices[0]
		}
		params = append(params, p)
	}
	draft := &SavedDraft{
		Name: strings.TrimSpace(in.Name), Description: strings.TrimSpace(in.Description), Tags: in.Tags,
		Folder: strings.Trim(strings.TrimSpace(in.Folder), "/"), Params: params, Writes: readOnlyPolicy(sql) != nil,
	}
	if draft.Tags == nil {
		draft.Tags = []string{}
	}
	draft.Params = withParams(store.SavedQuery{SQL: sql, Params: params})
	if in.Replace != "" && s.saved != nil {
		old, err := queryFor(s.saved, s.history, c.state.SessionID, in.Replace)
		if err != nil {
			return fail("there is no saved query " + in.Replace + "; call list_saved_queries for the paths")
		}
		draft.ReplacePath = old.Path
		draft.Folder = old.Folder
	}
	item := ChatItem{Kind: ItemSavedQuery, Text: draft.Description, SQL: sql, Draft: draft}
	check := "The database planned it without errors."
	if err := plannable(sql); err != nil {
		item.Unchecked, item.CheckDetail = true, err.Error()
		check = "It was not checked: " + err.Error()
	} else if err := s.plan(ctx, c.state.SessionID, sql, draft.Params); err != nil {
		item.CheckDetail = err.Error()
		check = "Planning it failed: " + err.Error() + ". Fix it and propose it again."
	} else {
		item.Checked = true
	}
	s.add(c, item)
	return ai.ToolResult{CallID: call.ID, Content: "Shown to the user, who saves it with one click; it is not saved yet. " + check}
}

// SaveDraft saves the saved query the model wrote in a chat's item, as a
// new file or over the one it replaces.
func (s *AskService) SaveDraft(chatID string, item int) (store.SavedQuery, error) {
	s.mu.Lock()
	c, ok := s.chats[chatID]
	if !ok || item < 0 || item >= len(c.state.Items) || c.state.Items[item].Draft == nil {
		s.mu.Unlock()
		return store.SavedQuery{}, errors.New("that draft is gone")
	}
	it := c.state.Items[item]
	s.mu.Unlock()
	d := it.Draft
	oldPath := d.ReplacePath
	if d.SavedPath != "" {
		oldPath = d.SavedPath // saved before: save over it
	}
	conn, _ := s.history.connection(c.state.SessionID)
	q, err := saveQuery(s.saved.For(conn.Name), boardsOf(s.boards, conn.Name), store.SavedQuery{
		Name: d.Name, Description: d.Description, Tags: d.Tags, Folder: d.Folder, Params: d.Params, SQL: it.SQL,
		Connection: conn.Name,
	}, oldPath)
	if err != nil {
		return q, err
	}
	s.update(c, item, func(it *ChatItem) { it.Draft.SavedPath = q.Path })
	s.keep(c)
	return q, nil
}

func (s *AskService) objects(ctx context.Context, sessionID string) ([]driver.Object, error) {
	return s.mgr.Objects(ctx, sessionID)
}

func (s *AskService) listTables(ctx context.Context, sessionID string) (string, int, error) {
	objs, err := s.objects(ctx, sessionID)
	if err != nil {
		return "", 0, err
	}
	var b strings.Builder
	n := 0
	for _, o := range objs {
		if o.Kind != driver.KindTable && o.Kind != driver.KindView {
			continue
		}
		if n == 500 {
			b.WriteString("… and more\n")
			break
		}
		n++
		fmt.Fprintf(&b, "%s.%s (%s", o.Schema, o.Name, o.Kind)
		if o.RowEstimate >= 0 && o.Kind == driver.KindTable {
			fmt.Fprintf(&b, ", about %d rows", o.RowEstimate)
		}
		b.WriteString(")\n")
	}
	if n == 0 {
		return "No tables or views.", 0, nil
	}
	return b.String(), n, nil
}

// describe writes the tables' columns, and their keys, indexes and
// constraints when the context allows them.
func (s *AskService) describe(ctx context.Context, c *chat, names []string) (string, []string, error) {
	objs, err := s.objects(ctx, c.state.SessionID)
	if err != nil {
		return "", nil, err
	}
	var b strings.Builder
	var found []string
	for _, name := range names {
		o, ok := findObject(objs, name)
		if !ok {
			fmt.Fprintf(&b, "%s: no such table or view.\n\n", name)
			continue
		}
		st, err := s.mgr.Structure(ctx, c.state.SessionID, o)
		if err != nil {
			fmt.Fprintf(&b, "%s: %v\n\n", name, err)
			continue
		}
		found = append(found, o.Name)
		fmt.Fprintf(&b, "%s.%s (%s)\n", o.Schema, o.Name, o.Kind)
		tn := c.notes.Tables[tableKey(o)]
		if tn.Note != "" {
			b.WriteString("  -- " + oneLine(tn.Note) + "\n")
		}
		for _, col := range st.Columns {
			fmt.Fprintf(&b, "  %s %s", col.Name, col.Type)
			if col.NotNull {
				b.WriteString(" not null")
			}
			if c.keys && len(col.Keys) > 0 {
				b.WriteString(" [" + strings.Join(col.Keys, ", ") + "]")
			}
			if len(col.Choices) > 0 {
				b.WriteString(" one of: " + strings.Join(col.Choices, ", "))
			}
			if cn, ok := tn.Columns[col.Name]; ok {
				b.WriteString(" -- " + oneLine(cn.Note))
			}
			b.WriteString("\n")
		}
		if c.keys {
			for _, ix := range st.Indexes {
				fmt.Fprintf(&b, "  index: %s\n", ix.Definition)
			}
			for _, k := range st.Constraints {
				fmt.Fprintf(&b, "  %s: %s\n", k.Kind, k.Definition)
			}
		}
		b.WriteString("\n")
	}
	return b.String(), found, nil
}

// findObject finds "table" or "schema.table", preferring public.
func findObject(objs []driver.Object, name string) (driver.Object, bool) {
	schema, table, qualified := strings.Cut(strings.Trim(name, `" `), ".")
	if !qualified {
		table, schema = schema, ""
	}
	var match driver.Object
	found := false
	for _, o := range objs {
		if o.Kind != driver.KindTable && o.Kind != driver.KindView {
			continue
		}
		if !strings.EqualFold(o.Name, table) || (schema != "" && !strings.EqualFold(o.Schema, schema)) {
			continue
		}
		if !found || o.Schema == "public" {
			match, found = o, true
		}
	}
	return match, found
}

var (
	firstWord = regexp.MustCompile(`^\s*(?:\(\s*)*([A-Za-z]+)`)
	comments  = regexp.MustCompile(`(?s)--[^\n]*|/\*.*?\*/`)
	// Functions that act outside the read-only transaction: on other
	// sessions, the server, files, locks or settings that outlive it.
	sideEffects = regexp.MustCompile(`(?i)\b(pg_terminate_backend|pg_cancel_backend|pg_reload_conf|pg_rotate_logfile|pg_sleep\w*|dblink\w*|lo_\w+|pg_(try_)?advisory\w*|set_config|pg_notify|pg_read_(binary_)?file|pg_ls_\w+|pg_stat_file|pg_switch_wal|pg_create_restore_point|pg_promote|pg_logical_emit_message|pg_file_\w+)\s*\(`)
)

// readOnlyPolicy allows only statements that read: the transaction is
// read-only as well, and this stops functions that act outside it.
func readOnlyPolicy(sql string) error {
	clean := comments.ReplaceAllString(sql, " ")
	m := firstWord.FindStringSubmatch(clean)
	if m == nil || !slices.Contains([]string{"select", "with", "values", "table", "show", "explain"}, strings.ToLower(m[1])) {
		return errors.New("Ask Rida runs only statements that read (SELECT, WITH, VALUES, TABLE, SHOW, EXPLAIN); propose a change instead")
	}
	if f := sideEffects.FindStringSubmatch(clean); f != nil {
		return fmt.Errorf("%s acts outside a read-only query, so Ask Rida does not run it", f[1])
	}
	return nil
}

// plannable says whether EXPLAIN may be put before a proposal to check it.
// A proposal starting with ANALYZE or EXPLAIN would become EXPLAIN ANALYZE,
// which runs the statement; only statements EXPLAIN plans without running
// are checked, and none that calls a function acting outside the
// transaction.
func plannable(sql string) error {
	m := firstWord.FindStringSubmatch(comments.ReplaceAllString(sql, " "))
	if m == nil || !slices.Contains([]string{"select", "with", "values", "insert", "update", "delete", "merge"}, strings.ToLower(m[1])) {
		return errors.New("only SELECT, INSERT, UPDATE, DELETE and MERGE are planned before you run them")
	}
	if f := sideEffects.FindStringSubmatch(sql); f != nil {
		return fmt.Errorf("it calls %s, which acts outside a transaction", f[1])
	}
	return nil
}

// resultForModel is a query result as the model sees it: rows only when
// allowed, masked columns replaced, long values cut.
func resultForModel(cols []driver.Column, rows [][]*string, truncated, allowed bool, masks []maskRule, m *masker) string {
	var b strings.Builder
	names := make([]string, len(cols))
	for i, c := range cols {
		names[i] = c.Name + " " + c.Type
	}
	more := ""
	if truncated {
		more = " (more not read)"
	}
	fmt.Fprintf(&b, "%d rows%s. Columns: %s\n", len(rows), more, strings.Join(names, ", "))
	if !allowed {
		b.WriteString("Row values are not shared with this model; the user sees them in Rida.")
		return b.String()
	}
	rule := make([]*maskRule, len(cols))
	for i, c := range cols {
		if r, ok := ruleFor(c.Name, masks); ok {
			rule[i] = &r
		}
	}
	for _, row := range rows[:min(len(rows), rowsForModel)] {
		cells := make([]string, len(row))
		for i, v := range row {
			switch {
			case v == nil:
				cells[i] = "NULL"
			case rule[i] != nil:
				cells[i] = m.Mask(*v, rule[i].column, cols[i].Type, rule[i].mode)
			case len(*v) > maxCellForModel:
				cells[i] = (*v)[:maxCellForModel] + "…"
			default:
				cells[i] = *v
			}
		}
		b.WriteString(strings.Join(cells, " | ") + "\n")
	}
	if len(rows) > rowsForModel {
		fmt.Fprintf(&b, "… %d more rows not shown\n", len(rows)-rowsForModel)
	}
	return b.String()
}

// recordSent keeps what is about to go to the model, for "What was sent".
func (s *AskService) recordSent(c *chat, req ai.Request) {
	tokens := func(text string) int { return (len(text) + 3) / 4 }
	var parts []SentPart
	notes := 0
	if c.notesText != "" {
		notes = tokens(c.notesText)
	}
	parts = append(parts, SentPart{Label: "Instructions and tools", Tokens: tokens(req.System) - notes + tokens(fmt.Sprint(req.Tools))})
	if notes > 0 {
		parts = append(parts, SentPart{Label: "Your semantic notes", Tokens: notes})
	}
	var question, schema, results, answers, queries int
	var text strings.Builder
	fmt.Fprintf(&text, "[system]\n%s\n\n", req.System)
	toolNames := map[string]string{}
	for _, m := range req.Messages {
		for _, call := range m.ToolCalls {
			toolNames[call.ID] = call.Name
		}
	}
	for _, m := range req.Messages {
		switch {
		case m.Role == ai.RoleAssistant:
			answers += tokens(m.Text)
			fmt.Fprintf(&text, "[assistant]\n%s\n", m.Text)
			for _, call := range m.ToolCalls {
				answers += tokens(string(call.Input))
				fmt.Fprintf(&text, "→ %s %s\n", call.Name, call.Input)
			}
			text.WriteString("\n")
		case len(m.ToolResults) > 0:
			for _, r := range m.ToolResults {
				if n := toolNames[r.CallID]; n == "describe" || n == "list_tables" {
					schema += tokens(r.Content)
				} else if n == "list_saved_queries" {
					queries += tokens(r.Content)
				} else {
					results += tokens(r.Content)
				}
				fmt.Fprintf(&text, "[%s result]\n%s\n\n", toolNames[r.CallID], r.Content)
			}
		default:
			question += tokens(m.Text)
			fmt.Fprintf(&text, "[user]\n%s\n\n", m.Text)
		}
	}
	parts = append(parts, SentPart{Label: "Your messages", Tokens: question})
	if schema > 0 {
		parts = append(parts, SentPart{Label: "Schema it read", Tokens: schema})
	}
	if results > 0 {
		parts = append(parts, SentPart{Label: "Query results", Tokens: results})
	}
	if queries > 0 {
		parts = append(parts, SentPart{Label: "Saved queries it read", Tokens: queries})
	}
	if answers > 0 {
		parts = append(parts, SentPart{Label: "Its earlier answers", Tokens: answers})
	}
	rowValues := "None sent"
	if c.rows && results > 0 {
		rowValues = "Rows it read"
		if len(c.masks) > 0 {
			rowValues += ", masked columns replaced"
		}
	}
	s.mu.Lock()
	s.lastSent = &SentRequest{At: time.Now(), Provider: c.provider.Name, Parts: parts, RowValues: rowValues, Text: text.String()}
	s.mu.Unlock()
}

func plural(n int, word string) string {
	if n == 1 {
		return "1 " + word
	}
	if strings.HasSuffix(word, "y") {
		return fmt.Sprintf("%d %sies", n, strings.TrimSuffix(word, "y"))
	}
	return fmt.Sprintf("%d %ss", n, word)
}

// engineLabel is the name of a connection's engine, such as PostgreSQL,
// or a general one when the driver is unknown.
func engineLabel(name string) string {
	if d, err := driver.Lookup(name); err == nil {
		return d.Info().Label
	}
	return "an SQL database"
}

// engineNote tells the model how statements are written for an engine
// whose language is not SQL; empty for SQL.
func engineNote(name string) string {
	if d, err := driver.Lookup(name); err == nil && d.Info().QueryNote != "" {
		return "\n\n" + d.Info().QueryNote
	}
	return ""
}

func systemPrompt(environment, engine string) string {
	return `You are Ask Rida, the assistant in Rida, a desktop database client. You help the user understand and fix the data in the database they are connected to: ` + engine + `, in ` + environment + `. Write SQL as ` + engine + ` reads it, with its own functions and syntax.

Use list_tables to see what exists and describe to read tables' columns and keys before writing SQL against them. Use run_readonly to answer from the data: it runs one statement that only reads (such as SELECT, WITH, SHOW or EXPLAIN), read-only with a 10 second limit, and returns at most 200 rows, so aggregate or add LIMIT. Rida draws a result as a chart when its first column is a label or date and the rest are numbers, one series each (up to eight): lines over dates, bars for a few labels. A label, a category and a number (day, status, count) is drawn as a series for each category. So for a trend or a breakdown, return the label first and then only the numbers to compare, named for what they are, ordered by the label. You may be told row values are not shared with you; then work from row counts and column names, and let the user read the rows in Rida.

The user keeps queries they run again as saved queries: files with a name, a description and :name parameters, which they run from Rida's Saved page and show on boards. Use list_saved_queries to see them. When the user asks for a query to keep, or a report they will run again, write it with propose_saved_query: put values they will change (dates, days, statuses, ids) in :name parameters with a type and a default, and give choices when there are a few. To change a saved query, pass its path as replace. The user saves it with one click; it is not saved until then.

When the user asks what to track or keep an eye on, or for a dashboard or board, look at the tables and check a few numbers first, then say in a few lines what is worth watching and why, and lay it out with propose_board: four to six tiles, each one statement that only reads, shown as a number (with the value before to compare, when there is one), a line over time, bars, a list or a table. The user creates it with one click.

You cannot change data or schema. When a change would help, call propose_change with one SQL statement and a one-line summary: Rida shows it to the user, who reviews it and runs it themselves. Never say a change was made.

Be brief and concrete. Lead with what you found, give the numbers, and say what you are unsure of. Do not repeat the tools' output in full; the user sees each step.`
}

func askTools() []ai.Tool {
	return []ai.Tool{
		{
			Name:        "list_tables",
			Description: "List the database's tables and views, with each table's estimated row count.",
			Schema:      map[string]any{"type": "object", "properties": map[string]any{}},
		},
		{
			Name:        "describe",
			Description: "Read tables' columns and types, and their keys, indexes and constraints when shared. Name tables as table or schema.table.",
			Schema: map[string]any{
				"type":       "object",
				"properties": map[string]any{"tables": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Tables or views to describe"}},
				"required":   []string{"tables"},
			},
		},
		{
			Name:        "run_readonly",
			Description: "Run one statement that only reads, and get its result. Say in purpose, in a few words, what it checks; the user sees it.",
			Schema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"sql":     map[string]any{"type": "string", "description": "One SELECT, WITH, VALUES, TABLE, SHOW or EXPLAIN statement"},
					"purpose": map[string]any{"type": "string", "description": "What it checks, such as \"pending orders by day, last 14 days\""},
				},
				"required": []string{"sql", "purpose"},
			},
		},
		{
			Name:        "list_saved_queries",
			Description: "List the user's saved queries: path, name, description, tags and parameters, and their SQL when the user shares queries.",
			Schema:      map[string]any{"type": "object", "properties": map[string]any{}},
		},
		{
			Name:        "propose_saved_query",
			Description: "Write a saved query for the user to keep and run again. It is checked by the database's planner and shown to the user, who saves it with one click.",
			Schema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"name":        map[string]any{"type": "string", "description": "A short name, as \"Unpaid orders older than N days\""},
					"description": map[string]any{"type": "string", "description": "One sentence: what it returns and in what order"},
					"sql":         map[string]any{"type": "string", "description": "One statement, with :name for each parameter"},
					"tags":        map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
					"folder":      map[string]any{"type": "string", "description": "A folder for it, as support or reports/weekly; empty for the top"},
					"params": map[string]any{
						"type": "array",
						"items": map[string]any{
							"type": "object",
							"properties": map[string]any{
								"name":    map[string]any{"type": "string"},
								"type":    map[string]any{"type": "string", "description": "int, numeric, text, date, timestamptz, bool or empty"},
								"default": map[string]any{"type": "string"},
								"choices": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Values to pick from; the first is the default"},
							},
							"required": []string{"name"},
						},
					},
					"replace": map[string]any{"type": "string", "description": "The path of a saved query this replaces, from list_saved_queries; empty for a new one"},
				},
				"required": []string{"name", "sql"},
			},
		},
		boardTool(),
		{
			Name:        "propose_change",
			Description: "Propose one statement that changes data or schema, for the user to review and run. It does not run.",
			Schema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"sql":     map[string]any{"type": "string", "description": "One SQL statement"},
					"summary": map[string]any{"type": "string", "description": "What it changes and why, in one sentence"},
				},
				"required": []string{"sql", "summary"},
			},
		},
	}
}

// plan has the database plan sql, with each parameter's default or NULL
// without one, in a read-only transaction: EXPLAIN does not run it.
func (s *AskService) plan(ctx context.Context, sessionID, sql string, params []store.SavedParam) error {
	values := map[string]*string{}
	types := map[string]string{}
	for _, p := range params {
		types[p.Name] = p.Type
		if v, ok := paramDefault(p); ok {
			values[p.Name] = &v
		} else {
			values[p.Name] = nil
		}
	}
	_, _, _, err := s.mgr.QueryReadOnlyParams(ctx, sessionID, "EXPLAIN "+sql, values, types, 1000, readTimeout)
	return err
}
