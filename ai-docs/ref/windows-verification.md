# Windows Verification

Go is not installed on the Windows target box, so Windows-gated code in
`internal/backend/windows` cannot be compiled or tested natively there.

## Local Cross-Compile Verification

From the development host, verify Windows compilation, vet rules, and test
binaries with:

- `CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build ./...`
- `./scripts/vet.sh`
- `go test -c` (for Windows-gated packages)

Pure-logic unit tests also run against synthetic fixtures (for example, DIB
conversion and named-pipe behavior).

## Live FFI Verification

Live Windows FFI behavior (real `EnumWindows`, GDI capture, Job Object
tree-kill, and `ShellExecuteExW`) is confirmed over the session bridge against
a real GUI session.
