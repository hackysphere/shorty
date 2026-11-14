FROM golang:1.27.4 AS builder
WORKDIR /app
COPY go.mod go.sum ./
RUN go mod download -x
COPY *.go *.tmpl *.html ./
RUN GOOS=linux CGO_ENABLED=0 go build -v -ldflags "-w -s" -trimpath -o /shorty

FROM scratch
WORKDIR /app
COPY --from=builder /shorty /app/shorty
EXPOSE 7291
CMD ["/app/shorty"]
