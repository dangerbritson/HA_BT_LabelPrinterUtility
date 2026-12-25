package main

import (
	"bytes"
	"image"
	"io"
	"log"
	"net"
	"strings"
	"time"
)

// serveRaw9100 nimmt Aufträge wie ein klassischer Netzwerkdrucker (JetDirect) an.
// PDFs und Bilder werden wie in der Oberfläche gerastert, alles andere geht als
// rohes TSPL unverändert an den Drucker.
func serveRaw9100(addr string, q *Queue, layout func() Layout, profile func() string) {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		log.Printf("Port 9100 not available: %v", err)
		return
	}
	log.Printf("Raw printing ready on %s", addr)
	for {
		c, err := ln.Accept()
		if err != nil {
			continue
		}
		go func(c net.Conn) {
			defer c.Close()
			data, err := readJob(c)
			from := strings.Split(c.RemoteAddr().String(), ":")[0]
			if err != nil || len(bytes.TrimSpace(data)) == 0 {
				return
			}
			j := &Job{Name: "Port 9100", Source: "Port 9100 " + from}
			if isPDF(data) || isImage(data) {
				pages, err := RenderDocument(data, profile(), layout())
				if err != nil {
					log.Printf("Port 9100: %v", err)
					return
				}
				for _, p := range pages {
					j.pages = append(j.pages, p.Mono)
					j.Notes = append(j.Notes, p.Notes...)
				}
			} else {
				j.raw = data
			}
			q.Submit(j)
		}(c)
	}
}

// readJob liest bis zum Verbindungsende; ein Auftrag endet spätestens 5 s nach dem letzten Byte.
func readJob(c net.Conn) ([]byte, error) {
	var buf bytes.Buffer
	b := make([]byte, 64<<10)
	for buf.Len() < maxUpload {
		c.SetReadDeadline(time.Now().Add(5 * time.Second))
		n, err := c.Read(b)
		buf.Write(b[:n])
		if err != nil {
			if err == io.EOF || isTimeout(err) {
				return buf.Bytes(), nil
			}
			return buf.Bytes(), err
		}
	}
	return buf.Bytes(), nil
}

func isTimeout(err error) bool {
	ne, ok := err.(net.Error)
	return ok && ne.Timeout()
}

func isImage(b []byte) bool {
	_, _, err := image.DecodeConfig(bytes.NewReader(b))
	return err == nil
}
