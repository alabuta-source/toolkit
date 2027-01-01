# toolkit

### install
```bash
go get -u github.com/alabuta-source/toolkit@latest
```
### Using token maker to generate token
```go
package main
import "github.com/alabuta-source/toolkit"

func GenerateToken(tokenID string, username string, expirationTime time.Time) (string, error) {
	symmetricKey := "12345678912345678912345678912345"
	tokenMaker := toolkit.NewTokenMaker(symmetricKey)
	
    token, err := tokenMaker.CreateToken(tokenID, username, expirationTime)
    if err != nil {
        return "", err
    }
    return token, nil
}

```

### Using token maker to validate token
```go  
package main
import "github.com/alabuta-source/toolkit"

func ValidateToken(token string) (*toolkit.TokenPayload, error) {
    symmetricKey := "12345678912345678912345678912345"
    tokenMaker := toolkit.NewTokenMaker(symmetricKey)
    
    payload, err := tokenMaker.ValidateToken(token)
    if err != nil {
        return nil, err
    }
    return payload, nil
}
```

### Using Email sender
```go
package main
import "github.com/alabuta-source/toolkit"

### ### Upload file using GCP Waitress
```go
package main
import (
	"encoding/json"
	"github.com/alabuta-source/toolkit"
	"github.com/gin-gonic/gin"
	"log"
	"net/http"
	"os"
)

//init a GCP waitress manager
func gcpKey(request *http.Request, bucket string) (toolkit.GCPWaitressManager, error) {
    key := new(toolkit.GCPBucketAuthJson)
    bytes, err := os.ReadFile("key.json")
    if err != nil {
        return nil, err
    }
    _ = json.Unmarshal(bytes, key)
    return toolkit.NewGCPWaitress(bucket, request, key)
}

//upload example, you can send any png or jpeg file
func upload(c *gin.Context) {
    prefix := c.Query("prefix")
    file, header, err := c.Request.FormFile("file")
    if err != nil {
        //handle error
        return
    }

    waitress, er := gcpKey(c.Request, "bucket name")
    if er != nil {
        //handle error
        return
    }

    // this method will return the object url
    // example: https://storage.googleapis.com/your-bucket/prefix/file.png
    url, wErr := waitress.UploadFile(file, header, prefix)
    if wErr != nil {
        //handle error
        return
    }
    c.JSON(http.StatusCreated, url)
}

// List all bucket files example.
// Just send the prefix to get all files
// example: users, and you'll get all users images
func listAll(c *gin.Context) {
    prefix := c.Query("prefix")
    waitress, er := gcpKey(c.Request, "bucket name")
    if er != nil {
        //handle error 
        return
    }

    //response example
    /*
        [
            "https://storage.googleapis.com/your-bucket/prefix/file.png"
            "https://storage.googleapis.com/your-bucket/prefix/file.jpeg"
        ]
    */
    urls, err := waitress.ListFiles(prefix)
    if err != nil {
        //handle error
        return
    }
    c.JSON(http.StatusOK, urls)
}

// This method is to delete a single file
func deleteFIle(c *gin.Context) {
    imgUrl := c.Query("url")
    waitress, er := gcpKey(c.Request, "bucket name")
    if er != nil {
        //handle error
        return
    }

    if err := waitress.DeleteFile(imgUrl); err != nil {
        if err != nil {
            //handle error
            return
        }
    }
    c.JSON(http.StatusOK, "done")
}

func main() {
    router := gin.Default()
    router.POST("/file", upload)
    router.GET("/files", listAll)
    router.DELETE("/file", deleteFIle)

    err := router.Run(":8080")
    if err != nil {
        //handle error
        return
    }
}
```



### Images in a private AWS bucket
```go
package main

import (
    "net/http"

    "github.com/alabuta-source/toolkit/aws"
    "github.com/gin-gonic/gin"
)

// Leave AccessKey and SecretKey empty to use the default AWS chain (environment variables, IAM role).
var bucket, _ = aws.NewAwsBucket(&aws.BucketConfig{
    BucketName: "my-bucket",
    Region:     "sa-east-1",
})

// The dashboard uploads the image. Persist the returned Key, never the URL: the URL is presigned and expires.
func uploadBanner(c *gin.Context) {
    file, header, err := c.Request.FormFile("file")
    if err != nil {
        c.JSON(http.StatusBadRequest, err.Error())
        return
    }

    object, err := bucket.Upload(c, &aws.UploadParams{Folder: "banners", File: file, FileHeader: header})
    if err != nil {
        // aws.ErrInvalidContentType and aws.ErrFileTooLarge are the client's fault
        c.JSON(http.StatusBadRequest, err.Error())
        return
    }
    c.JSON(http.StatusCreated, object) // {"key": "banners/<uuid>.png", "url": "...", "expires_at": "..."}
}

// The app reads the keys you persisted, with their presigned URLs. SignURLs makes no call to the bucket.
func listBanners(c *gin.Context) {
    keys := []string{"banners/a.png", "banners/b.webp"} // from your database, in your order
    objects, err := bucket.SignURLs(c, keys)
    if err != nil {
        c.JSON(http.StatusInternalServerError, err.Error())
        return
    }
    c.JSON(http.StatusOK, objects)
}
```

A URL stays the same for half of `URLExpiration` (24h by default), so the app can cache an image by its URL.
`GetFile` also checks that the image exists, `ListFolder` lists a folder newest first and `DeleteFile` removes an image.

### Releases
Each Go module has its own tags, prefixed with its directory: `v1.9.0` for the root module, `aws/v1.0.0` for
`github.com/alabuta-source/toolkit/aws`. The pipeline creates them, only for the modules a pull request changed:

- every push to a pull request into `main` tags `aws/v0.0.N-<branch>`, to try it with
  `go get github.com/alabuta-source/toolkit/aws@aws/v0.0.N-<branch>`
- the merge tags the next version and publishes a GitHub release: a `major`, `minor` or `patch` label decides the step,
  otherwise a `feature/` branch is a minor and anything else a patch
