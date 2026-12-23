package main

import (
	"log"

	commitlog "github.com/stescobedo92/json_commit/internal/log"
	"github.com/stescobedo92/json_commit/internal/server"
)

func main() {
	serv := server.NewHTTPServer(":8080", commitlog.NewLog(commitlog.Config{}))
	log.Fatal(serv.ListenAndServe())
}
