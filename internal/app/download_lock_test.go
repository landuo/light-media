package app

import (
	"testing"
	"time"
)

func TestDownloaderLocksAllowDifferentDownloadersAndSerializeSameDownloader(t *testing.T) {
	var app App
	unlockA := app.lockDownloader("downloader-a")
	released := false
	defer func() {
		if !released {
			unlockA()
		}
	}()

	acquiredB := make(chan struct{})
	go func() {
		unlockB := app.lockDownloader("downloader-b")
		close(acquiredB)
		unlockB()
	}()
	select {
	case <-acquiredB:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("a different downloader was blocked")
	}

	acquiredA := make(chan struct{})
	go func() {
		unlockSecondA := app.lockDownloader("downloader-a")
		close(acquiredA)
		unlockSecondA()
	}()
	select {
	case <-acquiredA:
		t.Fatal("the same downloader was locked twice at once")
	case <-time.After(100 * time.Millisecond):
	}
	unlockA()
	released = true
	select {
	case <-acquiredA:
	case <-time.After(2 * time.Second):
		t.Fatal("the same downloader did not unlock")
	}
}
