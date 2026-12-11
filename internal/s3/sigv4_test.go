package s3

import (
	"net/http"
	"strings"
	"testing"
	"time"
)

// Test vectors from the AWS "Signature Calculations for the Authorization Header" examples.
var (
	exampleSigner = Signer{AccessKey: "AKIAIOSFODNN7EXAMPLE", SecretKey: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY", Region: "us-east-1"}
	exampleTime   = time.Date(2013, 5, 24, 0, 0, 0, 0, time.UTC)
	emptyHash     = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
)

func TestSignGetObject(t *testing.T) {
	req, _ := http.NewRequest(http.MethodGet, "https://examplebucket.s3.amazonaws.com/test.txt", nil)
	req.Header.Set("Range", "bytes=0-9")
	exampleSigner.Sign(req, emptyHash, exampleTime)
	want := "Signature=f0e8bdb87c964420e857bd35b5d6ed310bd44f0170aba48dd91039c6036bdb41"
	if got := req.Header.Get("Authorization"); !strings.HasSuffix(got, want) {
		t.Fatalf("Authorization = %s, want suffix %s", got, want)
	}
}

func TestSignListObjects(t *testing.T) {
	req, _ := http.NewRequest(http.MethodGet, "https://examplebucket.s3.amazonaws.com/?max-keys=2&prefix=J", nil)
	exampleSigner.Sign(req, emptyHash, exampleTime)
	want := "Signature=34b48302e7b5fa45bde8084f4b7868a86f0a534bc59db6670ed5711ef69dc6f7"
	if got := req.Header.Get("Authorization"); !strings.HasSuffix(got, want) {
		t.Fatalf("Authorization = %s, want suffix %s", got, want)
	}
}

func TestURIEncode(t *testing.T) {
	if got := uriEncode("a b/c~"); got != "a%20b%2Fc~" {
		t.Fatalf("uriEncode = %q", got)
	}
}
