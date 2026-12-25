package main

import "fmt"

var a int = 1

func test() {
	a++
	fmt.Println(a)
}

func Read() {
	fmt.Println(a)
}
