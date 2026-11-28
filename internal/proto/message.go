package proto

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
)

// Message types, the value of the envelope's "type" field.
const (
	TypeHello   = "hello"   // player -> controller, first message after connect
	TypeState   = "state"   // controller -> player, full effective state
	TypePrepare = "prepare" // controller -> player, load but do not show
	TypeReady   = "ready"   // player -> controller, prepared state is loaded
	TypeCommit  = "commit"  // controller -> player, switch at a server time
	TypePing    = "ping"    // player -> controller, clock sync request
	TypePong    = "pong"    // controller -> player, clock sync reply
	TypeStatus  = "status"  // player -> controller, periodic report
)

// Message is one protocol message. The envelope is a JSON object whose
// "type" field names the message and whose other fields are the message's
// own, for example {"type":"commit","id":"s1","at_ms":1700000000000}.
type Message interface {
	Type() string
}

// Hello is the first message a player sends after connecting.
type Hello struct {
	DisplayID      string `json:"display_id"`
	AppliedVersion int64  `json:"applied_version"`
	PlayerVersion  string `json:"player_version"`
}

// StateMsg carries the display's full effective state. It is always safe to
// re-apply.
type StateMsg struct {
	State State `json:"state"`
}

// Prepare asks the player to load a state without showing it, and to answer
// with Ready once it is loaded and decodable.
type Prepare struct {
	ID    string `json:"id"`
	State State  `json:"state"`
}

// Ready answers a Prepare.
type Ready struct {
	ID string `json:"id"`
}

// Commit tells the player to show the prepared state with this ID at server
// time AtMS.
type Commit struct {
	ID   string `json:"id"`
	AtMS int64  `json:"at_ms"`
}

// Ping starts a clock sync sample. The player sends its own clock reading
// in T. (DESIGN.md §6.2 originally had the controller ping; it was reversed
// so the player can measure the round trip. Connection keepalive is done
// with WebSocket ping frames instead.)
type Ping struct {
	T int64 `json:"t"`
}

// Pong answers a Ping, echoing T and adding the controller's clock reading.
// The player computes rtt = now - T and offset = ServerMS - (T + rtt/2).
type Pong struct {
	T        int64 `json:"t"`
	ServerMS int64 `json:"server_ms"`
}

// Status is the player's periodic report.
//
// Version is the controller's state the player is following. Mode and
// Layer are what it shows, which differ from that state while it has
// failed: Failed then says why, and the player shows the content the
// intervention covers, or the fallback graphic, until a retry succeeds.
type Status struct {
	Mode         string   `json:"mode"`
	Layer        string   `json:"layer,omitempty"`
	Failed       string   `json:"failed,omitempty"`
	Version      int64    `json:"version"`
	ItemID       string   `json:"item_id"`       // asset on screen, playlist mode
	CachePending int      `json:"cache_pending"` // assets still downloading
	Errors       []string `json:"errors"`
	UptimeS      int64    `json:"uptime_s"`
}

func (Hello) Type() string    { return TypeHello }
func (StateMsg) Type() string { return TypeState }
func (Prepare) Type() string  { return TypePrepare }
func (Ready) Type() string    { return TypeReady }
func (Commit) Type() string   { return TypeCommit }
func (Ping) Type() string     { return TypePing }
func (Pong) Type() string     { return TypePong }
func (Status) Type() string   { return TypeStatus }

// constructors maps each known type to a function returning a pointer to a
// fresh value of it.
var constructors = map[string]func() Message{
	TypeHello:   func() Message { return &Hello{} },
	TypeState:   func() Message { return &StateMsg{} },
	TypePrepare: func() Message { return &Prepare{} },
	TypeReady:   func() Message { return &Ready{} },
	TypeCommit:  func() Message { return &Commit{} },
	TypePing:    func() Message { return &Ping{} },
	TypePong:    func() Message { return &Pong{} },
	TypeStatus:  func() Message { return &Status{} },
}

// ErrUnknownType reports an envelope whose type this package does not know.
var ErrUnknownType = errors.New("proto: unknown message type")

// Encode marshals a message into its envelope.
func Encode(m Message) ([]byte, error) {
	if m == nil {
		return nil, errors.New("proto: encode nil message")
	}
	if _, ok := constructors[m.Type()]; !ok {
		return nil, fmt.Errorf("%w %q", ErrUnknownType, m.Type())
	}
	body, err := json.Marshal(m)
	if err != nil {
		return nil, fmt.Errorf("proto: encode %s: %w", m.Type(), err)
	}
	if len(body) < 2 || body[0] != '{' {
		return nil, fmt.Errorf("proto: encode %s: not a JSON object", m.Type())
	}
	typ, _ := json.Marshal(m.Type())

	var buf bytes.Buffer
	buf.Grow(len(body) + len(typ) + 10)
	buf.WriteString(`{"type":`)
	buf.Write(typ)
	if len(body) > 2 { // not "{}"
		buf.WriteByte(',')
	}
	buf.Write(body[1:])
	return buf.Bytes(), nil
}

// Decode parses an envelope and returns the message as a value (not a
// pointer), so callers switch on concrete types:
//
//	switch m := msg.(type) {
//	case proto.Hello: ...
//	}
//
// A missing or unknown type is an error. Unknown fields are ignored, so a
// newer peer can add fields without breaking an older one.
func Decode(data []byte) (Message, error) {
	var env struct {
		Type *string `json:"type"`
	}
	if err := json.Unmarshal(data, &env); err != nil {
		return nil, fmt.Errorf("proto: decode envelope: %w", err)
	}
	if env.Type == nil {
		return nil, errors.New("proto: envelope has no type")
	}
	mk, ok := constructors[*env.Type]
	if !ok {
		return nil, fmt.Errorf("%w %q", ErrUnknownType, *env.Type)
	}
	m := mk()
	if err := json.Unmarshal(data, m); err != nil {
		return nil, fmt.Errorf("proto: decode %s: %w", *env.Type, err)
	}
	return deref(m), nil
}

// deref turns the pointer a constructor produced back into a value.
func deref(m Message) Message {
	switch v := m.(type) {
	case *Hello:
		return *v
	case *StateMsg:
		return *v
	case *Prepare:
		return *v
	case *Ready:
		return *v
	case *Commit:
		return *v
	case *Ping:
		return *v
	case *Pong:
		return *v
	case *Status:
		return *v
	}
	panic(fmt.Sprintf("proto: no deref for %T", m))
}
