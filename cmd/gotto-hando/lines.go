package main

import (
	"bufio"
	"io"
	"os"
	"strings"
)

// willUseStdin reports whether collectLines would read sequence lines from
// stdin for the given inputs (-f - or implicit piped stdin without positional
// lines). Checking this up front lets --cancel-on-stdin-eof fail fast with
// E_VALIDATE instead of blocking on an open stdin pipe.
func willUseStdin(fileFlag string, hasFile bool, positional []string, stdin io.Reader) bool {
	if hasFile {
		return fileFlag == "-"
	}
	if len(positional) > 0 {
		return false
	}
	return !isTerminal(stdin)
}

// collectLines resolves the input line source per SYNOPSIS (help.txt:11,
// :24-30): -f FILE (or stdin via "-") takes priority when given;
// otherwise positional [line ...] args are used, each split on an
// embedded "\n" (help.txt:24-25: "$'a\nb' passes two lines"); otherwise,
// when neither is given and stdin is not a terminal, stdin is read as a
// pipe. usedStdin reports whether sequence lines were read from stdin. It
// performs no comment/blank-line handling or syntax validation (SYNTAX,
// help.txt:134-176) - that belongs to the parser.
func collectLines(fileFlag string, hasFile bool, positional []string, stdin io.Reader) (lines []string, usedStdin bool, err error) {
	if hasFile {
		if fileFlag == "-" {
			lines, err = readAllLines(stdin)
			return lines, true, err
		}
		f, err := os.Open(fileFlag)
		if err != nil {
			return nil, false, err
		}
		defer f.Close()
		lines, err = readAllLines(f)
		return lines, false, err
	}
	if len(positional) > 0 {
		for _, p := range positional {
			lines = append(lines, strings.Split(p, "\n")...)
		}
		return lines, false, nil
	}
	if !isTerminal(stdin) {
		lines, err = readAllLines(stdin)
		return lines, true, err
	}
	return nil, false, nil
}

func readAllLines(r io.Reader) ([]string, error) {
	var lines []string
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for sc.Scan() {
		lines = append(lines, sc.Text())
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	return lines, nil
}

// isTerminal reports whether r is a character-device *os.File (the
// SYNOPSIS "stdin is a TTY" case, help.txt:29-30). Non-*os.File readers
// (as used in unit tests) are never treated as a terminal.
func isTerminal(r io.Reader) bool {
	f, ok := r.(*os.File)
	if !ok {
		return false
	}
	info, err := f.Stat()
	if err != nil {
		return false
	}
	return info.Mode()&os.ModeCharDevice != 0
}
