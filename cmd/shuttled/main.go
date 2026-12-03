// Command shuttled runs the shuttle reservation HTTP service.
package main

import (
	"flag"
	"log"
	"net/http"

	"example.com/feedback/task-45653"
	"example.com/feedback/task-45653/httpapi"
)

func main() {
	addr := flag.String("addr", ":8080", "listen address")
	flag.Parse()

	srv := &httpapi.Server{Svc: shuttle.NewService()}
	handler := srv.NewRouter()

	log.Printf("shuttle service listening on %s", *addr)
	if err := http.ListenAndServe(*addr, handler); err != nil {
		log.Fatal(err)
	}
}
