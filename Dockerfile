FROM golang:1.27.3 AS builder
WORKDIR /app
COPY go.mod go.sum ./
RUN go mod download -x
COPY *.go *.tmpl *.html ./
# TODO: see which of these are actually needed and which can be safely removed
RUN GOOS=linux CGO_ENABLED=0 go build -v -ldflags "-w -s" -trimpath -o /shorty

FROM scratch
WORKDIR /app
COPY --from=builder /shorty /app/shorty
CMD ["/app/shorty"]
