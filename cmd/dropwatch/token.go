package main

import (
	"flag"
	"fmt"
	"log"
	"os"
)

// runToken creates (or replaces) the API or feed token and prints it.
// Tokens are stored hashed, so an existing one can't be shown again;
// without a kind it only reports which tokens are set.
func runToken(args []string) {
	fs := flag.NewFlagSet("token", flag.ExitOnError)
	dbPath := fs.String("db", defaultDB(), "path to SQLite database")
	fs.Usage = func() {
		fmt.Fprintln(fs.Output(), "usage: dropwatch token [-db path] [api|feed]\n"+
			"without a kind, shows which tokens are set; with one, replaces that token and prints the new one")
		fs.PrintDefaults()
	}
	fs.Parse(args)
	kind := fs.Arg(0)
	if fs.NArg() > 1 || (kind != "" && kind != "api" && kind != "feed") {
		fs.Usage()
		os.Exit(2)
	}

	st, err := openStore(*dbPath)
	if err != nil {
		log.Fatalf("open database: %v", err)
	}
	defer st.Close()

	switch kind {
	case "":
		api, err := st.HasAPIToken()
		if err != nil {
			log.Fatal(err)
		}
		feed, err := st.HasFeedToken()
		if err != nil {
			log.Fatal(err)
		}
		fmt.Printf("api   %s\nfeed  %s\n", state(api), state(feed))
	case "api":
		printToken(st.NewAPIToken())
	case "feed":
		printToken(st.NewFeedToken())
	}
}

func state(set bool) string {
	if set {
		return "set"
	}
	return "none"
}

func printToken(token string, err error) {
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(token)
}
