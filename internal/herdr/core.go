package herdr

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/neyham/herdr-paddock/internal/model"
)

func Binary() string {
	if bin := os.Getenv("HERDR_BIN_PATH"); bin != "" {
		return bin
	}
	for _, name := range []string{"herdr", "hc", "herdr-core"} {
		if bin, err := exec.LookPath(name); err == nil {
			return bin
		}
	}
	return "herdr"
}

func IsCore(bin string) bool {
	name := strings.TrimSuffix(strings.ToLower(filepath.Base(bin)), ".exe")
	return name == "hc" || name == "herdr-core"
}

type terminal struct {
	Address, State, Title, Cwd string
	Labels                     map[string]string
	Status                     struct{ App, State, Title string }
	StatusMS                   int64 `json:"status_ms"`
	CreatedMS                  int64 `json:"created_ms"`
	Foreground                 struct{ PID int }
	Turn                       int
}

var addressPattern = regexp.MustCompile(`^([a-zA-Z0-9_][a-zA-Z0-9_.-]*/)?t[0-9a-z]+$`)

// Keep drafts and previews tied to a terminal incarnation and its foreground
// agent, even if Core later reuses a short address.
func (t terminal) id() string {
	return fmt.Sprintf("%s@%d@%d@%s", t.Address, t.CreatedMS, t.Foreground.PID, t.Status.App)
}

func Address(id string) string {
	addr, _, _ := strings.Cut(id, "@")
	if !addressPattern.MatchString(addr) {
		return ""
	}
	return addr
}

// hc ls only reports process liveness. The RPC returns agent state in one
// snapshot and avoids spawning one hc get per terminal every two seconds.
func coreList(bin string) ([]model.TabRow, int, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "connect")
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, 0, err
	}
	defer in.Close()
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, 0, err
	}
	if err := cmd.Start(); err != nil {
		return nil, 0, fmt.Errorf("no-herdr")
	}
	defer func() { _ = in.Close(); _ = cmd.Wait() }()
	if _, err = fmt.Fprintln(in, `{"jsonrpc":"2.0","id":1,"method":"terminal.list","params":{}}`); err != nil {
		return nil, 0, err
	}
	line, err := bufio.NewReader(io.LimitReader(out, maxRunOutput)).ReadBytes('\n')
	if err != nil {
		return nil, 0, fmt.Errorf("incomplete Core snapshot: %w", err)
	}
	return coreRows(line)
}

func coreRows(raw []byte) ([]model.TabRow, int, error) {
	var reply struct {
		ID     int
		Result struct{ Terminals []terminal }
	}
	if json.Unmarshal(raw, &reply) != nil || reply.ID != 1 || reply.Result.Terminals == nil {
		return nil, 0, fmt.Errorf("invalid Core snapshot")
	}
	var rows []model.TabRow
	spaces := map[string]bool{}
	for _, t := range reply.Result.Terminals {
		if t.State != "live" || t.Status.App == "" || !addressPattern.MatchString(t.Address) {
			continue
		}
		state := t.Status.State
		if state == "error" {
			state = "blocked"
		}
		ws, tab, ok := strings.Cut(t.Labels["where"], " / ")
		if !ok {
			tab = t.Address
		}
		if ws == "" {
			ws = "local"
		}
		if machine, _, remote := strings.Cut(t.Address, "/"); remote {
			ws = machine + " / " + ws
		}
		title := t.Status.Title
		if title == "" {
			title = t.Title
		}
		rev := int(t.StatusMS) + t.Turn
		// Core has no pane output counter. Keep active screens moving.
		if state == "working" {
			rev = int(time.Now().Unix())
		}
		row := model.TabRow{TabID: t.Labels["herdr.tab"], WorkspaceID: t.Labels["herdr.space"],
			PaneID: t.id(), WSLabel: oneLine(ws), TabLabel: oneLine(tab), Title: oneLine(title),
			Cwd: oneLine(t.Cwd), Agent: oneLine(t.Status.App), Status: state, StateSeq: int(t.StatusMS), Revision: rev}
		if model.IsAgentTab(row) {
			rows = append(rows, row)
			spaces[row.WorkspaceID+"\x00"+ws] = true
		}
	}
	return rows, len(spaces), nil
}

func corePrompt(bin, id, text string) error {
	addr := Address(id)
	if addr == "" {
		return fmt.Errorf("invalid Core address")
	}
	raw, err := run(bin, 3*time.Second, "get", addr, "--json")
	if err != nil {
		return err
	}
	var t terminal
	if json.Unmarshal(raw, &t) != nil || t.id() != id || t.State != "live" || t.Status.App == "" || t.CreatedMS <= 0 || t.Foreground.PID <= 0 {
		return fmt.Errorf("agent changed")
	}
	if t.Status.State != "idle" && t.Status.State != "working" {
		return fmt.Errorf("use hc attach %s", addr)
	}
	// The server checks the status again at delivery. Never force a dialog.
	_, err = run(bin, 8*time.Second, "send", "--if", t.Status.State, "--", addr, text)
	return err
}
