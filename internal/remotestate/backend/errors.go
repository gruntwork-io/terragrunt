package backend

import (
	"fmt"
)

// BucketCreationNotAllowed is the error for a missing bucket, container, or storage account that
// bootstrap would have to create while [Options.FailIfBucketCreationRequired] is set. Its value is the
// name of the missing resource.
type BucketCreationNotAllowed string

func (bucketName BucketCreationNotAllowed) Error() string {
	return fmt.Sprintf("Creation of remote state bucket %s is not allowed", string(bucketName))
}

// BucketDoesNotExistError is the error that is returned when the bucket does not exist.
type BucketDoesNotExistError struct {
	storage    string
	bucketName string
}

// NewS3BucketDoesNotExistError creates a new `BucketDoesNotExistError` instance for an S3 bucket.
func NewS3BucketDoesNotExistError(bucketName string) *BucketDoesNotExistError {
	return &BucketDoesNotExistError{storage: "S3", bucketName: bucketName}
}

// NewGCSBucketDoesNotExistError creates a new `BucketDoesNotExistError` instance for a GCS bucket.
func NewGCSBucketDoesNotExistError(bucketName string) *BucketDoesNotExistError {
	return &BucketDoesNotExistError{storage: "GCS", bucketName: bucketName}
}

// Error implements `error` interface.
func (err BucketDoesNotExistError) Error() string {
	return fmt.Sprintf("%s bucket %s does not exist", err.storage, err.bucketName)
}
