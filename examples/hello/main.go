// A static arm64 program for a scratch image without a shell.
package main

import (
	"fmt"
	"log"
	"os"
)

func main() {
	if len(os.Args) == 2 && os.Args[1] == "build" {
		if err := os.WriteFile("/message", []byte(os.Getenv("GREETING")+"\n"), 0644); err != nil {
			log.Fatal(err)
		}
		return
	}
	data, err := os.ReadFile("/message")
	if err != nil {
		log.Fatal(err)
	}
	fmt.Print(string(data))
}
