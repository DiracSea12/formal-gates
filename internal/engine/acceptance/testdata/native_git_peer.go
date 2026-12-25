// This executable records real Git calls and interrupts one selected native effect.
package main

import (
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
)

func main() {
	arguments := os.Args[1:]
	command := exec.Command(os.Getenv("CANDIDATE_NATIVE_GIT"), arguments...)
	command.Stdin, command.Stdout, command.Stderr = os.Stdin, os.Stdout, os.Stderr
	result := 0
	if err := command.Run(); err != nil {
		if exit, ok := err.(*exec.ExitError); ok {
			result = exit.ExitCode()
		} else {
			panic(err)
		}
	}
	directory, err := os.Getwd()
	if err != nil {
		panic(err)
	}
	log, err := os.OpenFile(os.Getenv("CANDIDATE_NATIVE_LOG"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0600)
	if err != nil {
		panic(err)
	}
	if _, err := fmt.Fprintln(log, directory+"\t"+strings.Join(arguments, "\t")); err != nil {
		panic(err)
	}
	if err := log.Close(); err != nil {
		panic(err)
	}
	operation := arguments
	for len(operation) > 0 {
		if len(operation) >= 2 && operation[0] == "-c" {
			operation = operation[2:]
		} else if strings.HasPrefix(operation[0], "--git-dir=") || strings.HasPrefix(operation[0], "--work-tree=") || operation[0] == "--literal-pathspecs" {
			operation = operation[1:]
		} else {
			break
		}
	}
	match := false
	message := ""
	if at := slices.Index(operation, "-m"); at >= 0 && at+1 < len(operation) {
		message = operation[at+1]
	}
	if len(operation) >= 2 {
		switch os.Getenv("CANDIDATE_NATIVE_STAGE") + ":" + operation[0] {
		case "workspace:worktree":
			match = operation[1] == "add"
		case "checkout:reset":
			match = operation[1] == "--hard"
		case "cleanup:worktree":
			match = operation[1] == "remove"
		case "promotion:merge":
			match = operation[1] == "--ff-only"
		case "squash:update-ref":
			match = operation[1] == "HEAD"
		case "track:add":
			match = operation[1] == "--all"
		case "pin:update-ref":
			match = strings.HasPrefix(operation[1], "refs/")
		case "artifact:restore":
			match = strings.HasPrefix(operation[1], "--source=")
		case "freeze:commit":
			match = strings.Contains(message, "formal-gates candidate ")
		case "promotion:commit-tree", "delivery:commit-tree":
			match = strings.Contains(message, "formal-gates 流程：")
		}
	}
	if result == 0 && match {
		marker, err := os.OpenFile(os.Getenv("CANDIDATE_NATIVE_MARKER"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err == nil {
			if err := marker.Close(); err != nil {
				panic(err)
			}
			parent, err := os.FindProcess(os.Getppid())
			if err != nil {
				panic(err)
			}
			if err := parent.Kill(); err != nil {
				panic(err)
			}
		} else if !os.IsExist(err) {
			panic(err)
		}
	}
	os.Exit(result)
}
