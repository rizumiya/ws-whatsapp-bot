FROM golang:1.26.12-alpine AS build
WORKDIR /src
COPY src/go.mod src/go.sum ./
RUN go mod download
COPY src/ .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/wa-bot ./cmd/api

FROM alpine:3.25
RUN apk add --no-cache ca-certificates tzdata && adduser -D -u 10001 app
WORKDIR /app
COPY --from=build /out/wa-bot /app/wa-bot
COPY src/public /app/public
USER app
ENV PORT=3000
EXPOSE 3000
CMD ["/app/wa-bot"]
