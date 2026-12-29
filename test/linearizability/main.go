// Command linearizability checks that a recorded history of a pgraft cluster
// is linearizable.  history.go describes the format of the history, and
// check.go how it is checked.
//
//	linearizability [-max-steps n] file...
//
// The files are parts of one history, for example one for each client.  The
// exit status is 0 if the history is linearizable, 1 if it is not, and 2 if it
// could not be read or the search was given up.
package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
)

func main() {
	maxSteps := flag.Int("max-steps", 20_000_000, "give up after this many steps of the search")
	flag.Parse()
	if flag.NArg() == 0 {
		fmt.Fprintln(os.Stderr, "usage: linearizability [-max-steps n] file...")
		os.Exit(2)
	}

	var ops []*Op
	for _, name := range flag.Args() {
		var err error
		if ops, err = readFile(name, ops); err != nil {
			fmt.Fprintf(os.Stderr, "%s: %v\n", name, err)
			os.Exit(2)
		}
	}
	summary(ops)

	steps, err := Check(ops, *maxSteps)
	var bad *violation
	switch {
	case err == nil:
		fmt.Printf("linearizable, found in %d steps\n", steps)
	case errors.As(err, &bad):
		fmt.Printf("NOT linearizable: %v\n", err)
		os.Exit(1)
	case errors.Is(err, errUndecided):
		fmt.Printf("undecided: gave up after %d steps\n", *maxSteps)
		os.Exit(2)
	default:
		fmt.Printf("the history cannot be checked: %v\n", err)
		os.Exit(2)
	}
}

func readFile(name string, ops []*Op) ([]*Op, error) {
	file, err := os.Open(name)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	return ReadHistory(file, ops)
}

func summary(ops []*Op) {
	kinds := []struct {
		name string
		is   func(*Op) bool
	}{
		{"consistent reads", func(o *Op) bool { return o.Read == readConsistent }},
		{"local reads", func(o *Op) bool { return o.Read == readLocal }},
		{"other operations", func(o *Op) bool { return o.Read == "" }},
	}
	for _, kind := range kinds {
		count := make(map[string]int)
		for _, o := range ops {
			if kind.is(o) {
				count[o.Outcome]++
			}
		}
		fmt.Printf("%s: %d ok, %d failed, %d unknown\n",
			kind.name, count[outcomeOK], count[outcomeFailed], count[outcomeUnknown])
	}
}
