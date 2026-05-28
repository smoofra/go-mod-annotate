# go-mod-annotate

Annotate a `go.mod` file to mark unused modules.

It's important to know what code is being included in your programs. Go
modules list all the dependencies, including indirect ones, of your program.

This can include dependencies used only for unit tests of modules your
program requires, or dependencies used only by packages your program
doesn't import, or enabled by tags your program does not enable.

This is a simple program that will read your `go.mod`, scan your
dependencies, and identify any that are actually unused by the programs
(packages with a main) in your module.   Unused packages are marked with a
comment.

In order to accomplish this, `go-mod-annotate` needs a list of tags that
your program might be built with.    These can be provided on the command line
using `--tags`, or with a comment in `go.mod` of the following form

```
// go-mod-annotate:tags tag1 tag2 
```

A default set of known tags is built in, they can be tuned off with an
exclamation point: `--tags !linux`.

`go-mod-annotate` does not use `go list`, so it does not need `GOOS`,
`GOARCH`, or any cgo variables to be set.

