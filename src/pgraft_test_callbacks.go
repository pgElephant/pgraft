//go:build pgraft_test

package main

/*
#include <stdlib.h>

// The member-list tests do not run a Raft worker or call PostgreSQL.
int pgraft_enqueue_for_apply_from_go(unsigned long long i, const char *s, unsigned long n) { abort(); }
unsigned long long pgraft_applied_index_from_go(void) { abort(); }
*/
import "C"

func testNodeListJSON() string {
	p := pgraft_go_get_nodes()
	defer pgraft_go_free_string(p)
	return C.GoString(p)
}
