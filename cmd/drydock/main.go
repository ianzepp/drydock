package main

import (
	"fmt"
	"os"
)

const version = "0.1.0-dev"

func run(args []string) int {
	if len(args) > 0 && (args[0] == "--version" || args[0] == "-v" || args[0] == "version") {
		fmt.Printf("drydock %s\n", version)
		return 0
	}
	fmt.Println("drydock: self-hosted GitHub REST and bare-git forge for Shipyard")
	fmt.Println("usage: drydock <serve|version>")
	return 0
}

func main() {
	os.Exit(run(os.Args[1:]))
}
