FROM golang:1.21-alpine

RUN apk add --no-cache mergerfs fuse

WORKDIR /app
COPY go.mod ./
COPY main.go .
RUN go build -o tierfs .

COPY config.json /etc/tierfs/config.json

CMD ["./tierfs", "/etc/tierfs/config.json"]
