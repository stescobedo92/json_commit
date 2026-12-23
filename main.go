package main

import (
	"log"

	commitlog "github.com/stescobedo92/json_commit/internal/log"
	"github.com/stescobedo92/json_commit/internal/server"
)

func main() {
	l, err := commitlog.NewLog(commitlog.Config{})
	if err != nil {
		log.Fatal(err)
	}
	serv := server.NewHTTPServer(":8080", l)
	log.Fatal(serv.ListenAndServe())
}
