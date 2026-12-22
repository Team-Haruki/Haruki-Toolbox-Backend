package data

import (
	"context"
	"strconv"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// Callers that ask for far more than their share slow the others of their group
// down, but do not lock them out: any account can get a token for a public
// OAuth2 client, and a second address is easy to come by.
func TestAFloodLocksNobodyOutOfPublishedReads(t *testing.T) {
	user := func(client, name string) PublishedReader {
		return PublishedReader{Surface: "oauth2", ClientID: client, Caller: name}
	}
	var many []PublishedReader
	for i := range 30 {
		many = append(many, user("x", "u"+strconv.Itoa(i)))
	}
	address := func(name string) PublishedReader { return PublishedReader{Surface: "public", Caller: name} }
	for _, tc := range []struct {
		name   string
		flood  []PublishedReader
		others []PublishedReader
		// tries is how often a read may ask, a second after each 503.
		tries int
	}{
		{"two users of a client", []PublishedReader{user("x", "a"), user("x", "b")}, []PublishedReader{user("x", "c"), user("y", "d"), address("e")}, 1},
		{"four users of a client", []PublishedReader{user("x", "a"), user("x", "b"), user("x", "c"), user("x", "d")}, []PublishedReader{user("x", "e"), user("y", "f")}, 1},
		// One round of them takes longer than a read waits.
		{"thirty users of a client", many, []PublishedReader{user("x", "a")}, 3},
		{"thirty users of another client", many, []PublishedReader{user("y", "a")}, 1},
		{"two addresses", []PublishedReader{address("a"), address("b")}, []PublishedReader{address("c"), user("x", "d")}, 1},
		{"six addresses", []PublishedReader{address("a"), address("b"), address("c"), address("d"), address("e"), address("f")}, []PublishedReader{address("g"), user("x", "h")}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const renderTime = 200 * time.Millisecond
				read := func(reader PublishedReader) bool {
					release, _, ok := publishedRenders.Acquire(t.Context(), publishedReadPatience, reader.renderShares()...)
					if ok {
						time.Sleep(renderTime)
						release()
					}
					return ok
				}
				flooding, stop := context.WithCancel(t.Context())
				var flood, others sync.WaitGroup
				for _, reader := range tc.flood {
					for range 200 / len(tc.flood) {
						flood.Go(func() {
							for flooding.Err() == nil {
								if !read(reader) {
									time.Sleep(20 * time.Millisecond)
								}
							}
						})
					}
				}
				time.Sleep(time.Second)
				for _, reader := range tc.others {
					others.Go(func() {
						for i := range 20 {
							tries := 1
							for !read(reader) {
								if tries == tc.tries {
									t.Errorf("read %d of %+v was refused", i, reader)
									break
								}
								tries++
								time.Sleep(time.Second)
							}
							time.Sleep(50 * time.Millisecond)
						}
					})
				}
				others.Wait()
				stop()
				flood.Wait()
				if publishedRenders.Running() != 0 || publishedRenders.Waiting() != 0 {
					t.Error("places are still held")
				}
			})
		})
	}
}
