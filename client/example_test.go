package client_test

import (
	"context"
	"fmt"
	"log"

	"github.com/stescobedo92/json_commit/client"
)

// Append a record and read it back.
func Example() {
	c, err := client.New("http://localhost:8080", client.WithTopic("orders"))
	if err != nil {
		log.Fatal(err)
	}
	ctx := context.Background()

	offset, err := c.Produce(ctx, client.Record{Key: "order-42", Value: []byte("created")})
	if err != nil {
		log.Fatal(err)
	}
	rec, err := c.Read(ctx, offset)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("%d %s %s\n", rec.Offset, rec.Key, rec.Value)
}

// Process every record of a topic, continuing where the group left off the
// last time.
func ExampleClient_Tail() {
	c, err := client.New("http://localhost:8080", client.WithTopic("orders"))
	if err != nil {
		log.Fatal(err)
	}

	err = c.Tail(context.Background(), client.TailOptions{Group: "billing"}, func(r client.Record) error {
		fmt.Printf("%d: %s\n", r.Offset, r.Value)
		return nil // the offset is committed once the record is processed
	})
	log.Fatal(err)
}
