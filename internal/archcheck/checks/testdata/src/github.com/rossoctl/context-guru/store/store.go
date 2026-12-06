// Package store is a stub of the store package of this repo for the m1 testdata.
package store

type Store interface {
	Put(key string, payload []byte)
	Get(key string) ([]byte, bool)
	MarkSticky(session, id string)
}

func PutStash(s Store, key string, payload []byte) bool { return true }
