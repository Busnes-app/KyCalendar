package tasks

import (
	"bytes"
	"encoding/base64"
	"errors"
	"testing"
	"time"

	"github.com/emersion/go-ical"
)

func TestImageType(t *testing.T) {
	png := append([]byte("\x89PNG\r\n\x1a\n"), bytes.Repeat([]byte{1}, 16)...)
	jpeg := append([]byte{0xff, 0xd8, 0xff, 0xe0}, bytes.Repeat([]byte{2}, 16)...)
	webp := append([]byte("RIFF\x24\x00\x00\x00WEBP"), bytes.Repeat([]byte{3}, 16)...)

	if got := ImageType(png); got != "image/png" {
		t.Fatalf("png: got %q", got)
	}
	if got := ImageType(jpeg); got != "image/jpeg" {
		t.Fatalf("jpeg: got %q", got)
	}
	if got := ImageType(webp); got != "image/webp" {
		t.Fatalf("webp: got %q", got)
	}
	for name, b := range map[string][]byte{
		"empty":         nil,
		"mz exe":        []byte("MZ\x90\x00\x03\x00\x00\x00\x04\x00\x00\x00"),
		"svg":           []byte(`<svg xmlns="http://www.w3.org/2000/svg"/>`),
		"gif":           []byte("GIF89a......"),
		"wav":           []byte("RIFF\x00\x00\x00\x00WAVE"),
		"truncated png": []byte("\x89PNG"),
		"truncated web": []byte("RIFF\x00\x00\x00\x00WEB"),
	} {
		if got := ImageType(b); got != "" {
			t.Errorf("%s: got %q, want empty", name, got)
		}
	}
}

func TestAddImageChecksDeclaredTypeAndExtension(t *testing.T) {
	png := append([]byte("\x89PNG\r\n\x1a\n"), bytes.Repeat([]byte{1}, 32)...)
	jpeg := append([]byte{0xff, 0xd8, 0xff, 0xe0}, bytes.Repeat([]byte{2}, 32)...)
	webp := append([]byte("RIFF\x24\x00\x00\x00WEBP"), bytes.Repeat([]byte{3}, 32)...)
	mz := []byte("MZ\x90\x00\x03\x00\x00\x00\x04\x00\x00\x00\xff\xff\x00\x00")

	newCal := func(t *testing.T) *ical.Calendar {
		t.Helper()
		title := "t"
		cal, err := New("uid-1", Patch{Title: &title}, "", "", time.Now())
		if err != nil {
			t.Fatal(err)
		}
		return cal
	}

	for name, img := range map[string]Image{
		"png matching":      {Name: "shot.png", Type: "image/png", Data: png},
		"jpeg matching jpg": {Name: "shot.jpg", Type: "image/jpeg", Data: jpeg},
		"jpeg matching ext": {Name: "SHOT.JPEG", Type: "IMAGE/JPEG", Data: jpeg},
		"webp matching":     {Name: "shot.webp", Type: "image/webp", Data: webp},
		"omitted type":      {Name: "shot.png", Data: png},
		"no extension":      {Name: "clipboard", Type: "image/png", Data: png},
		"empty name":        {Type: "image/webp", Data: webp},
	} {
		t.Run("accept/"+name, func(t *testing.T) {
			cal := newCal(t)
			if err := AddImage(cal, img); err != nil {
				t.Fatalf("AddImage(%s): %v", name, err)
			}
			imgs := Images(cal)
			if len(imgs) != 1 || imgs[0].Type != ImageType(img.Data) || !bytes.Equal(imgs[0].Data, img.Data) {
				t.Fatalf("Images(%s): got %+v", name, imgs)
			}
		})
	}

	for name, tc := range map[string]struct {
		img  Image
		want error
	}{
		"mz labelled png":   {img: Image{Name: "fake.png", Type: "image/png", Data: mz}, want: ErrBadImage},
		"jpeg declared png": {img: Image{Name: "fake.png", Type: "image/png", Data: jpeg}, want: ErrImageTypeMismatch},
		"png declared webp": {img: Image{Name: "fake.webp", Type: "image/webp", Data: png}, want: ErrImageTypeMismatch},
		"png declared exe":  {img: Image{Name: "shot.png", Type: "application/x-msdownload", Data: png}, want: ErrImageTypeMismatch},
		"jpeg named png":    {img: Image{Name: "fake.png", Data: jpeg}, want: ErrImageTypeMismatch},
		"png named exe":     {img: Image{Name: "payload.exe", Data: png}, want: ErrImageTypeMismatch},
		"png named svg":     {img: Image{Name: "icon.svg", Data: png}, want: ErrImageTypeMismatch},
		"png trailing dot":  {img: Image{Name: "shot.png.", Data: png}, want: ErrImageTypeMismatch},
		"empty bytes":       {img: Image{Name: "empty.png", Type: "image/png", Data: nil}, want: ErrBadImage},
		"oversize":          {img: Image{Name: "big.png", Type: "image/png", Data: append(png, make([]byte, MaxImageBytes)...)}, want: ErrBadImage},
	} {
		t.Run("reject/"+name, func(t *testing.T) {
			cal := newCal(t)
			err := AddImage(cal, tc.img)
			if !errors.Is(err, tc.want) {
				t.Fatalf("AddImage(%s) = %v, want %v", name, err, tc.want)
			}
			if imgs := Images(cal); len(imgs) != 0 {
				t.Fatalf("rejected image left %d stored attachments", len(imgs))
			}
		})
	}
}

func TestImagesIgnoresNonImageAttachments(t *testing.T) {
	title := "t"
	cal, err := New("uid-2", Patch{Title: &title}, "", "", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	m, err := Master(cal)
	if err != nil {
		t.Fatal(err)
	}
	for _, raw := range [][]byte{
		[]byte("MZ\x90\x00\x03\x00\x00\x00\x04\x00\x00\x00"),
		[]byte("<script>alert(1)</script>"),
	} {
		p := ical.NewProp("ATTACH")
		p.Params.Set("ENCODING", "BASE64")
		p.Params.Set(ical.ParamValue, "BINARY")
		p.Params.Set("FMTTYPE", "image/png")
		p.Params.Set("FILENAME", "fake.png")
		p.Value = base64.StdEncoding.EncodeToString(raw)
		m.Props.Add(p)
	}
	if imgs := Images(cal); len(imgs) != 0 {
		t.Fatalf("Images returned %d non-image attachments, want 0", len(imgs))
	}
}
