FROM golang:1.21-alpine

RUN apk add --no-cache mergerfs fuse

WORKDIR /app
COPY go.mod go.sum ./
COPY main.go .
COPY config.json /etc/tierfs/config.json
RUN go build -o tierfs .

CMD ["./tierfs", "/etc/tierfs/config.json"]
