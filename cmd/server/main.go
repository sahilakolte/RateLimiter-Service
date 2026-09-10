// Command server starts the RateLimiter-as-a-Service HTTP API.
//
// just get a real process listening on a port, with a health
// check endpoint that a container orchestrator (or you, with curl) can hit.
// No rate-limiting logic yet
package main

import (
	"log"
	"os"

	"ratelimiter/internal/server"
)

func main() {
	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}

	srv := server.New()
	srv.Addr = ":" + port

	log.Printf("ratelimiter server listening on :%s", port)
	if err := srv.ListenAndServe(); err != nil {
		log.Fatalf("server exited with error: %v", err)
	}
}
