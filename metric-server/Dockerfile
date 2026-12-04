FROM golang:1.27.4 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=linux \
    go build -trimpath -ldflags="-s -w" -o /out/app .

FROM debian:latest
WORKDIR /app
COPY --from=build /out/app .
RUN chmod +x  ./app
CMD ["./app"]

