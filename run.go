package main

import (
	"bufio"
	"fmt"
	"os"

	"strings"
)

func main() {
	scan_in := bufio.NewReader(os.Stdin)

	for {
		fmt.Print("Func -> ")
		text, err := scan_in.ReadString('\n')
		if err != nil {
			return // input closed (Ctrl+Z / end of piped input)
		}
		text = strings.TrimSpace(text)

		func_got, ok := FuncMap[text]
		if !ok {
			fmt.Println("no such func:", text)
			continue
		}
		func_got()
	}
}
