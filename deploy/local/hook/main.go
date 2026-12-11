// Command hook stands in for Discord in `make local`: it takes what the agents
// post to a webhook on :7788 and logs the titles. The web UI's Notifications
// page shows the messages and what became of each.
package main

import (
	"encoding/json"
	"io"
	"log"
	"net/http"
)

func main() {
	http.HandleFunc("POST /api/webhooks/{id}/{token}", func(w http.ResponseWriter, r *http.Request) {
		var m struct {
			Embeds []struct{ Title string }
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&m); err != nil {
			http.Error(w, `{"message": "Invalid Form Body"}`, http.StatusBadRequest)
			return
		}
		for _, e := range m.Embeds {
			log.Printf("%s", e.Title)
		}
		w.WriteHeader(http.StatusNoContent)
	})
	http.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {})
	log.Fatal(http.ListenAndServe(":7788", nil))
}
