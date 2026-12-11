// Command mockprovider plays a KYC provider for the KYC scheduler example.
// Every workflow node sends each request, so it prints a line only for the
// first copy of each request.
//
//	GET  /kyc/{id}                  the applicant's status: pending, approved or rejected
//	POST /kyc/{id}/approve          set the status to approved
//	POST /kyc/{id}/reject           set the status to rejected
//	POST /kyc/{id}/reset            set the status back to pending
//	POST /kyc/{id}/events/{event}   the workflow reports submitted or expired
package main

import (
	"flag"
	"fmt"
	"log"
	"net/http"
	"sync"
	"time"
)

type provider struct {
	mu       sync.Mutex
	statuses map[string]string
	seen     map[string]bool
	schedule map[string]string
}

func main() {
	addr := flag.String("addr", ":3001", "listen address")
	flag.Parse()

	p := &provider{statuses: map[string]string{}, seen: map[string]bool{}, schedule: map[string]string{}}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /kyc/{id}", p.status)
	mux.HandleFunc("POST /kyc/{id}/{action}", p.set)
	mux.HandleFunc("POST /kyc/{id}/events/{event}", p.event)

	log.SetFlags(0)
	say("mock KYC provider listening on %s", *addr)
	srv := &http.Server{Addr: *addr, Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	log.Fatal(srv.ListenAndServe())
}

func say(format string, args ...any) {
	log.Printf("%s  %s", time.Now().Format("15:04:05"), fmt.Sprintf(format, args...))
}

// first reports whether key is new. Repeats are the same request from other nodes.
func (p *provider) first(key string) bool {
	if p.seen[key] {
		return false
	}
	p.seen[key] = true
	return true
}

func (p *provider) status(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	defer p.mu.Unlock()
	id, fire := r.PathValue("id"), r.URL.Query().Get("fire")
	st := p.statuses[id]
	if st == "" {
		st = "pending"
	}
	if p.first("poll/" + id + "/" + fire) {
		say("poll     %-8s fire=%-3s -> %s", id, fire, st)
	}
	fmt.Fprint(w, st)
}

func (p *provider) set(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	defer p.mu.Unlock()
	id := r.PathValue("id")
	switch r.PathValue("action") {
	case "approve":
		p.statuses[id] = "approved"
	case "reject":
		p.statuses[id] = "rejected"
	case "reset":
		p.statuses[id] = "pending"
	default:
		http.NotFound(w, r)
		return
	}
	say("status   %-8s now %s", id, p.statuses[id])
	fmt.Fprint(w, p.statuses[id])
}

func (p *provider) event(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	defer p.mu.Unlock()
	id, ev, q := r.PathValue("id"), r.PathValue("event"), r.URL.Query()
	switch ev {
	case "submitted":
		sch := q.Get("schedule")
		if p.first("submitted/" + id + "/" + q.Get("at")) {
			note := "new schedule"
			if prev, ok := p.schedule[id]; ok && prev == sch {
				note = "same schedule as before"
			} else if ok {
				note = "DIFFERENT schedule from " + short(prev)
			}
			p.schedule[id] = sch
			say("submit   %-8s schedule=%s (%s)", id, short(sch), note)
		}
	case "expired":
		if p.first("expired/" + id) {
			say("expired  %-8s fire=%s, deadline passed without a decision", id, q.Get("fire"))
		}
	default:
		http.NotFound(w, r)
		return
	}
	fmt.Fprint(w, "ok")
}

func short(s string) string {
	if len(s) > 10 {
		return s[:10] + "…"
	}
	return s
}
