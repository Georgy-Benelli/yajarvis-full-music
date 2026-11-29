package main

import (
	"io"
	"log"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// Only a complete duration command from a real Alice voice turn is actionable.
var seekPhrase = regexp.MustCompile("^(перемотай|промотай|отмотай) (вперед |назад )?(на )?(?:([0-9]{1,4}|[а-я]+) )?(секунду|секунды|секунд|минуту|минуты|минут)( вперед| назад)?$")
var numberWords = map[string]int{
	"одну": 1, "один": 1, "два": 2, "две": 2, "три": 3, "четыре": 4, "пять": 5,
	"шесть": 6, "семь": 7, "восемь": 8, "девять": 9, "десять": 10, "пятнадцать": 15,
	"двадцать": 20, "тридцать": 30, "сорок": 40, "пятьдесят": 50, "шестьдесят": 60,
}

func relativeSeek(phrase string) time.Duration {
	m := seekPhrase.FindStringSubmatch(strings.ReplaceAll(commandWords(phrase), "ё", "е"))
	if m == nil {
		return 0
	}
	before, after := strings.TrimSpace(m[2]), strings.TrimSpace(m[6])
	if before != "" && after != "" && before != after {
		return 0
	}
	n, err := strconv.Atoi(m[4])
	if err != nil {
		n = numberWords[m[4]]
	}
	if m[4] == "" && (m[5] == "секунду" || m[5] == "минуту") {
		n = 1
	}
	d := time.Duration(n) * time.Second
	if strings.HasPrefix(m[5], "минут") {
		d *= 60
	}
	if before == "назад" || after == "назад" || (before == "" && after == "" && m[1] == "отмотай") {
		return -d
	}
	return d
}

// Keep the ALSA output open. Forward seeks discard PCM from the current
// decoder. A backwards seek reopens the already downloaded track.
type seekPCM struct {
	source   io.Reader
	restart  func() (io.Reader, error)
	pending  *atomic.Int64
	position int64
	duration time.Duration
	moved    func(time.Duration)
	atEnd    bool
}

func byteTime(n int64) time.Duration {
	return time.Duration(n/(bytesPerSecond/1000)) * time.Millisecond
}

func (s *seekPCM) Read(b []byte) (int, error) {
	delta := time.Duration(s.pending.Swap(0))
	if delta != 0 && !s.atEnd {
		current := byteTime(s.position)
		target := min(s.duration, max(0, current+delta))
		dest := target.Milliseconds() * (bytesPerSecond / 1000)
		if dest < s.position {
			src, err := s.restart()
			if err != nil {
				return 0, err
			}
			s.source = src
			s.position = 0
		}
		var n int64
		var err error
		if target == s.duration {
			n, err = io.Copy(io.Discard, s.source)
			s.atEnd = true
		} else {
			n, err = io.CopyN(io.Discard, s.source, dest-s.position)
		}
		s.position += n
		if err != nil {
			return 0, err
		}
		s.moved(s.duration - target)
		log.Printf("FkCensorData: seek %+d ms, position %d ms", delta.Milliseconds(), target.Milliseconds())
	}
	if s.atEnd {
		return 0, io.EOF
	}
	n, err := s.source.Read(b)
	s.position += int64(n)
	return n, err
}
