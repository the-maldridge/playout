// Command fakeplayer is a headless player for tests: it speaks the display
// protocol and logs what it receives. It must build with CGO_ENABLED=0.
package main

import "fmt"

var version = "dev"

func main() {
	fmt.Println("fakeplayer", version)
}
