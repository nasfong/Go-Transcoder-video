package main

import (
	"context"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

type VideoService struct {
	minioClient *minio.Client
	bucket      string
}

type TranscodeRequest struct {
	VideoKey string `json:"video_key" binding:"required"`
	Quality  string `json:"quality"`
}

type TranscodeResponse struct {
	Status      string `json:"status"`
	Message     string `json:"message"`
	TranscodedKey string `json:"transcoded_key,omitempty"`
}

func NewVideoService() (*VideoService, error) {
	endpoint := getEnv("MINIO_ENDPOINT", "localhost:9000")
	accessKey := getEnv("MINIO_ACCESS_KEY", "minioadmin")
	secretKey := getEnv("MINIO_SECRET_KEY", "minioadmin")
	bucket := getEnv("MINIO_BUCKET", "videos")
	useSSL := getEnv("MINIO_USE_SSL", "false") == "true"

	client, err := minio.New(endpoint, &minio.Options{
		Creds:  credentials.NewStaticV4(accessKey, secretKey, ""),
		Secure: useSSL,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to create minio client: %w", err)
	}

	// Ensure bucket exists
	ctx := context.Background()
	exists, err := client.BucketExists(ctx, bucket)
	if err != nil {
		return nil, fmt.Errorf("failed to check bucket: %w", err)
	}
	if !exists {
		err = client.MakeBucket(ctx, bucket, minio.MakeBucketOptions{})
		if err != nil {
			return nil, fmt.Errorf("failed to create bucket: %w", err)
		}
		log.Printf("Bucket %s created", bucket)
	}

	return &VideoService{
		minioClient: client,
		bucket:      bucket,
	}, nil
}

func (vs *VideoService) TranscodeVideo(ctx context.Context, videoKey, quality string) (string, error) {
	tmpDir := "./tmp"
	os.MkdirAll(tmpDir, 0755)
	defer os.RemoveAll(tmpDir)

	// Download from MinIO
	inputPath := filepath.Join(tmpDir, "input"+filepath.Ext(videoKey))
	obj, err := vs.minioClient.GetObject(ctx, vs.bucket, videoKey, minio.GetObjectOptions{})
	if err != nil {
		return "", fmt.Errorf("failed to get object: %w", err)
	}
	defer obj.Close()

	inputFile, err := os.Create(inputPath)
	if err != nil {
		return "", fmt.Errorf("failed to create input file: %w", err)
	}
	defer inputFile.Close()

	if _, err = io.Copy(inputFile, obj); err != nil {
		return "", fmt.Errorf("failed to download video: %w", err)
	}

	// Transcode with FFmpeg
	outputPath := filepath.Join(tmpDir, "output.mp4")
	if err := vs.transcodeWithFFmpeg(inputPath, outputPath, quality); err != nil {
		return "", fmt.Errorf("transcoding failed: %w", err)
	}

	// Upload back to MinIO
	outputKey := strings.TrimSuffix(videoKey, filepath.Ext(videoKey)) + "_" + quality + ".mp4"
	outputFile, err := os.Open(outputPath)
	if err != nil {
		return "", fmt.Errorf("failed to open output file: %w", err)
	}
	defer outputFile.Close()

	info, err := outputFile.Stat()
	if err != nil {
		return "", fmt.Errorf("failed to stat output file: %w", err)
	}

	_, err = vs.minioClient.PutObject(ctx, vs.bucket, outputKey, outputFile, info.Size(), minio.PutObjectOptions{
		ContentType: "video/mp4",
	})
	if err != nil {
		return "", fmt.Errorf("failed to upload transcoded video: %w", err)
	}

	return outputKey, nil
}

func (vs *VideoService) transcodeWithFFmpeg(inputPath, outputPath, quality string) error {
	var args []string
	
	switch quality {
	case "720p":
		args = []string{"-i", inputPath, "-vf", "scale=-2:720", "-c:v", "libx264", "-preset", "fast", "-crf", "23", "-c:a", "aac", "-b:a", "128k", outputPath}
	case "480p":
		args = []string{"-i", inputPath, "-vf", "scale=-2:480", "-c:v", "libx264", "-preset", "fast", "-crf", "23", "-c:a", "aac", "-b:a", "128k", outputPath}
	case "1080p":
		args = []string{"-i", inputPath, "-vf", "scale=-2:1080", "-c:v", "libx264", "-preset", "fast", "-crf", "23", "-c:a", "aac", "-b:a", "192k", outputPath}
	default:
		args = []string{"-i", inputPath, "-c:v", "libx264", "-preset", "fast", "-crf", "23", "-c:a", "aac", "-b:a", "128k", outputPath}
	}

	cmd := exec.Command("ffmpeg", args...)
	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("ffmpeg error: %w, output: %s", err, output)
	}
	return nil
}

func (vs *VideoService) StreamVideo(c *gin.Context, videoKey string) error {
	obj, err := vs.minioClient.GetObject(context.Background(), vs.bucket, videoKey, minio.GetObjectOptions{})
	if err != nil {
		return err
	}
	defer obj.Close()

	stat, err := obj.Stat()
	if err != nil {
		return err
	}

	fileSize := stat.Size
	contentType := getContentType(videoKey)

	// Set standard headers
	c.Header("Content-Type", contentType)
	c.Header("Accept-Ranges", "bytes")
	c.Header("Cache-Control", "public, max-age=3600")
	c.Header("Content-Disposition", fmt.Sprintf("inline; filename=%q", filepath.Base(videoKey)))

	// Handle Range requests
	rangeHeader := c.GetHeader("Range")
	if rangeHeader != "" {
		start, end, err := parseRangeHeader(rangeHeader, fileSize)
		if err != nil {
			c.Header("Content-Range", fmt.Sprintf("bytes */%d", fileSize))
			c.Status(http.StatusRequestedRangeNotSatisfiable)
			return nil
		}

		rangeLength := end - start + 1
		c.Header("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, fileSize))
		c.Header("Content-Length", fmt.Sprintf("%d", rangeLength))
		c.Status(http.StatusPartialContent)

		// Close the full object and fetch only the requested range
		obj.Close()

		opts := minio.GetObjectOptions{}
		rangeObj, err := vs.minioClient.GetObject(context.Background(), vs.bucket, videoKey, opts)
		if err != nil {
			return err
		}
		defer rangeObj.Close()

		// Seek to start position
		if _, err := rangeObj.Seek(start, io.SeekStart); err != nil {
			// Fallback: read and discard bytes if seek not supported
			if _, err := io.CopyN(io.Discard, rangeObj, start); err != nil {
				return err
			}
		}

		// Copy only the requested range
		if _, err := io.CopyN(c.Writer, rangeObj, rangeLength); err != nil && err != io.EOF {
			return err
		}
		return nil
	}

	// Full file streaming
	c.Header("Content-Length", fmt.Sprintf("%d", fileSize))
	if _, err := io.Copy(c.Writer, obj); err != nil && err != io.EOF {
		return err
	}
	return nil
}

// parseRangeHeader parses HTTP Range header (e.g., "bytes=0-1023" or "bytes=500-")
func parseRangeHeader(rangeHeader string, fileSize int64) (int64, int64, error) {
	if !strings.HasPrefix(rangeHeader, "bytes=") {
		return 0, 0, fmt.Errorf("invalid range header format")
	}

	rangeSpec := strings.TrimPrefix(rangeHeader, "bytes=")
	parts := strings.Split(rangeSpec, "-")

	if len(parts) != 2 {
		return 0, 0, fmt.Errorf("invalid range spec")
	}

	var start, end int64

	// Parse start
	if parts[0] == "" {
		// Suffix range like "bytes=-500" (last 500 bytes)
		if parts[1] == "" {
			return 0, 0, fmt.Errorf("invalid range")
		}
		suffixLen, err := parseRangeValue(parts[1])
		if err != nil {
			return 0, 0, err
		}
		start = fileSize - suffixLen
		if start < 0 {
			start = 0
		}
		end = fileSize - 1
	} else {
		var err error
		start, err = parseRangeValue(parts[0])
		if err != nil {
			return 0, 0, err
		}

		// Parse end
		if parts[1] == "" {
			// Open-ended range like "bytes=500-"
			end = fileSize - 1
		} else {
			var err error
			end, err = parseRangeValue(parts[1])
			if err != nil {
				return 0, 0, err
			}
		}
	}

	// Validate range
	if start < 0 || start >= fileSize {
		return 0, 0, fmt.Errorf("start out of range")
	}
	if end < start || end >= fileSize {
		end = fileSize - 1
	}

	return start, end, nil
}

// parseRangeValue parses a single range value
func parseRangeValue(s string) (int64, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, fmt.Errorf("empty range value")
	}
	val, err := fmt.Sscanf(s, "%d", new(int64))
	if err != nil || val != 1 {
		return 0, fmt.Errorf("invalid range value: %s", s)
	}
	var result int64
	fmt.Sscanf(s, "%d", &result)
	return result, nil
}

// getContentType returns the appropriate MIME type based on file extension
func getContentType(filename string) string {
	ext := strings.ToLower(filepath.Ext(filename))
	switch ext {
	case ".mp4":
		return "video/mp4"
	case ".webm":
		return "video/webm"
	case ".mkv":
		return "video/x-matroska"
	case ".avi":
		return "video/x-msvideo"
	case ".mov":
		return "video/quicktime"
	case ".flv":
		return "video/x-flv"
	case ".m3u8":
		return "application/vnd.apple.mpegurl"
	case ".ts":
		return "video/mp2t"
	case ".3gp":
		return "video/3gpp"
	case ".ogv":
		return "video/ogg"
	default:
		return "video/mp4"
	}
}

func main() {
	vs, err := NewVideoService()
	if err != nil {
		log.Fatal("Failed to initialize video service:", err)
	}

	r := gin.Default()

	// CORS middleware
	r.Use(func(c *gin.Context) {
		c.Writer.Header().Set("Access-Control-Allow-Origin", "*")
		c.Writer.Header().Set("Access-Control-Allow-Credentials", "true")
		c.Writer.Header().Set("Access-Control-Allow-Headers", "Content-Type, Content-Length, Accept-Encoding, X-CSRF-Token, Authorization, accept, origin, Cache-Control, X-Requested-With")
		c.Writer.Header().Set("Access-Control-Allow-Methods", "POST, OPTIONS, GET, PUT, DELETE")

		if c.Request.Method == "OPTIONS" {
			c.AbortWithStatus(204)
			return
		}

		c.Next()
	})
	r.GET("/health", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"status": "ok"})
	})

	// Transcode endpoint
	r.POST("/api/transcode", func(c *gin.Context) {
		var req TranscodeRequest
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(http.StatusBadRequest, TranscodeResponse{
				Status:  "error",
				Message: err.Error(),
			})
			return
		}

		if req.Quality == "" {
			req.Quality = "720p"
		}

		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
			defer cancel()

			outputKey, err := vs.TranscodeVideo(ctx, req.VideoKey, req.Quality)
			if err != nil {
				log.Printf("Transcoding failed: %v", err)
				return
			}
			log.Printf("Transcoding completed: %s -> %s", req.VideoKey, outputKey)
		}()

		c.JSON(http.StatusAccepted, TranscodeResponse{
			Status:  "accepted",
			Message: "Transcoding started",
		})
	})

	// Streaming endpoint
	r.GET("/api/stream/:key", func(c *gin.Context) {
		videoKey := c.Param("key")
		if err := vs.StreamVideo(c, videoKey); err != nil {
			c.JSON(http.StatusNotFound, gin.H{"error": "Video not found"})
			return
		}
	})

	// Get presigned URL for direct download
	r.GET("/api/download/:key", func(c *gin.Context) {
		videoKey := c.Param("key")
		presignedURL, err := vs.minioClient.PresignedGetObject(
			context.Background(),
			vs.bucket,
			videoKey,
			time.Hour*1,
			nil,
		)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{"url": presignedURL.String()})
	})

	port := getEnv("PORT", "8080")
	log.Printf("Starting server on port %s", port)
	if err := r.Run(":" + port); err != nil {
		log.Fatal("Failed to start server:", err)
	}
}

func getEnv(key, defaultValue string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return defaultValue
}