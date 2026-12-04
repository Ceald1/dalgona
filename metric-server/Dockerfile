FROM golang:1.27.3-trixie AS build
WORKDIR /app
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=linux \
    go build -trimpath -ldflags="-s -w" -o /out/app .

FROM debian:latest
COPY --from=build /out/app /app
RUN chmod +x /app

CMD ["/app"]
