FROM golang:1.25-alpine

RUN apk add --no-cache git bash curl ca-certificates

# Optional: pre-warm Go module cache for offline --internal sandbox builds.
# Copy your local watermill go.mod/go.sum here and run `go mod download`.
WORKDIR /workspace
