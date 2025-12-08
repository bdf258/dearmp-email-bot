# Build Stage
FROM golang:1.23-alpine AS builder

WORKDIR /app

# Install git for dependencies
RUN apk add --no-cache git

# Copy go mod and sum files
COPY go.mod go.sum ./
RUN go mod download

# Copy source code
COPY . .

# Build the binary
RUN CGO_ENABLED=0 GOOS=linux go build -o ingest-bot main.go

# Runtime Stage
FROM alpine:latest

WORKDIR /root/

# Install CA certificates for HTTPS calls to Supabase
RUN apk --no-cache add ca-certificates

COPY --from=builder /app/ingest-bot .

# Expose port
EXPOSE 8080

# Run
CMD ["./ingest-bot"]
