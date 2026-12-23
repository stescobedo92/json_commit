package main

import (
	"log"

	"github.com/stescobedo92/json_commit/internal/broker"
	"github.com/stescobedo92/json_commit/internal/server"
)

func main() {
	b, err := broker.Open(broker.Config{AutoCreateTopics: true})
	if err != nil {
		log.Fatal(err)
	}
	serv := server.NewHTTPServer(":8080", server.Config{Broker: b})
	log.Fatal(serv.ListenAndServe())
}
