FROM golang:1.26-alpine AS builder

WORKDIR /src/server
COPY server/go.mod server/go.sum ./
RUN go mod download && go mod verify

COPY server/ ./
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/myherodotus .

FROM gcr.io/distroless/static-debian12:nonroot

WORKDIR /app
COPY --from=builder /out/myherodotus /app/myherodotus
COPY site /app/site
COPY prompts /app/templates
COPY server/favicon.ico /app/favicon.ico

ENV GIN_MODE=release
ENV PORT=8080
EXPOSE 8080

ENTRYPOINT ["/app/myherodotus"]
