package storedb

// DB returns the connection or transaction the queries run on. It exists for
// the few statements sqlc cannot express because their shape depends on the
// request (the segment filter of a contact list); they use it with
// parameters only. The generated files of this package are produced by sqlc;
// this one is written by hand.
func (q *Queries) DB() DBTX { return q.db }
