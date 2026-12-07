# Prototype: HTML to text on real mail (issue #35)

Throwaway. Question: is "use the text/plain part when it is non-empty, else convert the HTML with a small walker over golang.org/x/net/html" readable on real mail?

Run:

    go run . samples samples/out

For each `<name>.eml` in the input folder it writes into the output folder:

- `<name>.clean.txt`: the read view (headers, attachment list, then text/plain if non-empty, else the walker output)
- `<name>.html`: the original HTML part, if any
- `<name>.walker.txt`: the walker run on the HTML part, even when text/plain exists

`samples/` holds six hand-written public mails. The walker is the code below `// ---- the walker ----` in main.go.
