FROM golang:1.27.5-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /server ./cmd/server

FROM alpine:3.24
RUN apk add --no-cache ffmpeg ca-certificates && adduser -D -H -u 10001 app
COPY --from=build /server /server
USER app
ENTRYPOINT ["/server"]
