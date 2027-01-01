package server

import (
	"log"
	"net/http"
	"sync"
)

// Only the local Windows dashboard can control the desktop widget. Serialize
// changes so a second tab can't start a copy while the first is shutting down.
type widgetControl struct {
	mu      sync.Mutex
	running func() (bool, error)
	set     func(bool) error
}

func (c *widgetControl) serve(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Enabled *bool `json:"enabled"`
	}
	if r.Method == http.MethodPost {
		if err := readJSON(r, &in); err != nil || in.Enabled == nil {
			writeJSON(w, 400, map[string]string{"error": "Supply enabled as true or false."})
			return
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if in.Enabled != nil {
		if err := c.set(*in.Enabled); err != nil {
			log.Printf("widget: %v", err)
			writeJSON(w, 500, map[string]string{"error": "Couldn't change the Windows widget. Check the widget log."})
			return
		}
	}
	on, err := c.running()
	if err != nil || in.Enabled != nil && on != *in.Enabled {
		log.Printf("widget: running=%v, err=%v", on, err)
		writeJSON(w, 500, map[string]string{"error": "Couldn't confirm the Windows widget's state."})
		return
	}
	writeJSON(w, 200, map[string]bool{"enabled": on})
}
