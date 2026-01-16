FROM golang:1.21-alpine AS builder

# Install FFmpeg
RUN apk add --no-cache ffmpeg

WORKDIR /app

# Copy go mod file
COPY go.mod ./

# Copy source code
COPY . .

# Download dependencies and generate go.sum
RUN go mod download && go mod tidy

# Build the application
RUN CGO_ENABLED=0 GOOS=linux go build -mod=mod -o video-transcoder .

# Final stage
FROM alpine:latest

# Install FFmpeg and ca-certificates
RUN apk add --no-cache ffmpeg ca-certificates

WORKDIR /app

# Copy binary from builder
COPY --from=builder /app/video-transcoder .

# Create tmp directory
RUN mkdir -p /app/tmp

EXPOSE 8080

CMD ["./video-transcoder"]