module github.com/jeffdafoe/llm-memory-api/scripts/release-archive

go 1.26.0

// Same toolchain as go/server and go/client (LLM-1305); stale-pins.sh
// checks that the three agree.
toolchain go1.27.5
