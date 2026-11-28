package control

import (
	"testing"

	"github.com/the-maldridge/playout/internal/controller/service"
)

func TestResultView(t *testing.T) {
	labels := map[string]string{"all": "All displays", "group:3": "Group Lobby"}
	content, inter := service.LayerContent, service.LayerIntervention
	for name, tc := range map[string]struct {
		res   result
		title string
		sum   string
		warn  bool
	}{
		"takeover": {result{Action: ActionPage, Layer: inter, Target: "group:3", Committed: 2}, "Took over Group Lobby with a web page", "applied to 2.", false},
		"content page": {result{Action: ActionPage, Layer: content, Target: "group:3", Committed: 2},
			"Set the content of Group Lobby to a web page", "applied to 2.", false},
		"mixed": {result{Action: ActionPlaylist, Layer: content, Target: "all", Committed: 1, FellBack: 1, Offline: 2, Unchanged: 3},
			"Set the content of All displays to a playlist",
			"applied to 1, 1 fell back (not ready in time; switched without sync), 2 offline (will update when they connect), 3 unchanged (an intervention or a narrower setting covers them).", true},
		"empty target":       {result{Action: ActionBlank, Layer: inter, Target: "all"}, "Blanked All displays", "no displays are in this target yet.", false},
		"no-op clear":        {result{Action: ActionClear, Layer: inter, Target: "group:3", NoOp: true}, "Group Lobby had no intervention set", "Nothing changed.", false},
		"end intervention":   {result{Action: ActionClear, Layer: inter, Target: "all", Committed: 4}, "Ended the intervention on All displays", "applied to 4.", false},
		"no-op content":      {result{Action: ActionClear, Layer: content, Target: "all", NoOp: true}, "All displays had no content set", "Nothing changed.", false},
		"fallback":           {result{Action: ActionFallback, Committed: 3}, "Changed the fallback graphic", "sent to 3 connected display(s); the rest get it when they connect.", false},
		"fallback, none on":  {result{Action: ActionFallback}, "Changed the fallback graphic", "sent to 0 connected display(s); the rest get it when they connect.", false},
		"content then clear": {result{Action: ActionClear, Layer: content, Target: "group:3", Unchanged: 2}, "Cleared the content of Group Lobby", "applied to 0, 2 unchanged (an intervention or a narrower setting covers them).", false},
	} {
		got := tc.res.view(labels)
		if got.Title != tc.title || got.Summary != tc.sum || got.Warn != tc.warn {
			t.Errorf("%s: %+v", name, got)
		}
	}
}
