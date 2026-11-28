// Command player shows what the controller tells it to in a full-screen
// WebView. It must build with CGO_ENABLED=0; see AGENTS.md.
package main

import "fmt"

var version = "dev"

func main() {
	fmt.Println("player", version)
}
