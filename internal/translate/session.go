package translate

import "github.com/jamestelfer/acp-bridge/internal/crushevent"

// session reads a session event. Crush resends the whole session on every
// change to it, so each kind its record gives is reported only when it changed.
func (t *Translator) session(change string, s *crushevent.Session) []Update {
	if change == "deleted" {
		if st := t.sessions[s.ID]; st != nil {
			clear(st.told[:])
		}
		return nil
	}
	st := t.state(s.ID)
	st.record = s
	st.records++
	var out []Update
	for k := range kinds {
		u := st.changed(Kind(k), s)
		if u == nil || (change == "created" && kinds[k].record.knownOnCreate) {
			continue
		}
		out = append(out, *u)
	}
	return out
}

// FeedSession consumes a stored session's record, as the server's session list
// returns it once parsed, and returns an update for each kind whose value the
// editor does not have. It catches up on lost session events.
func (t *Translator) FeedSession(s *crushevent.Session) []Update {
	return t.session(storedChange, s)
}

// AttachSession consumes the record of a stored session an editor attaches to,
// and returns an update for each kind that has a value, whatever was reported
// before. It leaves out the kinds the editor has from the session list. since is
// what Records gave before s was read from Crush: a record that came after that
// is newer than s, and is used in its place.
func (t *Translator) AttachSession(s *crushevent.Session, since int) []Update {
	st := t.state(s.ID)
	if st.records > since {
		s = st.record
	}
	var out []Update
	for k := range kinds {
		if r := kinds[k].record; r == nil || r.listed {
			continue
		}
		st.told[k] = nil
		if u := st.changed(Kind(k), s); u != nil {
			out = append(out, *u)
		}
	}
	return out
}

// Records returns how many records of the session the translator has consumed.
func (t *Translator) Records(sessionID string) int {
	if st := t.sessions[sessionID]; st != nil {
		return st.records
	}
	return 0
}

// untold stands for what the editor has of a kind it was told nothing of. It is
// never written.
var untold Update

// changed returns the update for kind k of the session's record when it
// differs from what the editor has, and records that the editor has it. It
// returns nil when nothing changed, and for a kind no record gives.
func (st *sessionState) changed(k Kind, s *crushevent.Session) *Update {
	r := kinds[k].record
	if r == nil {
		return nil
	}
	told := st.told[k]
	if told == nil {
		told = &untold
	}
	if r.same(told, s) {
		return nil
	}
	u := r.read(s)
	u.Kind, u.SessionID = k, s.ID
	st.told[k] = &u
	return &u
}

// contextTokens is how many tokens the session's context window holds. Crush's
// prompt_tokens and completion_tokens are the latest step's, so it is their
// sum, as Crush counts it to auto-summarise.
func contextTokens(s *crushevent.Session) int64 { return s.PromptTokens + s.CompletionTokens }

// KnowTitle records title as the one the editor already has for the session,
// so a session event that repeats it reports nothing.
func (t *Translator) KnowTitle(sessionID, title string) {
	t.state(sessionID).told[SessionInfoChanged] = &Update{Kind: SessionInfoChanged, SessionID: sessionID, Title: title}
}

// Title returns the session's title as the translator last saw or was told it.
func (t *Translator) Title(sessionID string) string {
	if st := t.sessions[sessionID]; st != nil && st.told[SessionInfoChanged] != nil {
		return st.told[SessionInfoChanged].Title
	}
	return ""
}
