# syntax=docker/dockerfile:1

# ---- build stage ----
FROM golang:1.26 AS builder
WORKDIR /src
COPY go.mod ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build \
    -trimpath -ldflags="-s -w" \
    -o /out/flooddispatch ./cmd/server

# ---- runtime stage (static binary only) ----
FROM scratch AS runtime
COPY --from=builder /out/flooddispatch /flooddispatch
EXPOSE 52160
ENTRYPOINT ["/flooddispatch"]
