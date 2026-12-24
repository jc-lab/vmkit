package deploy

import (
	"encoding/xml"
	"io"
	"strings"
	"testing"
)

func TestAnswers(t *testing.T) {
	a := Answers{ComputerName: "pc", User: "사용자", Password: `<&"'>`, AutoLogon: true, Locale: "ko-KR"}
	b, err := a.XML("amd64")
	if err != nil {
		t.Fatal(err)
	}
	d := xml.NewDecoder(strings.NewReader(string(b)))
	passwords := 0
	for {
		k, err := d.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("%v\n%s", err, b)
		}
		if c, ok := k.(xml.CharData); ok && string(c) == a.Password {
			passwords++
		}
	}
	if passwords != 2 || strings.Count(string(b), `processorArchitecture="amd64"`) != 3 {
		t.Errorf("%s", b)
	}
	if _, err := (Answers{User: "a:b"}).XML("amd64"); err == nil {
		t.Error("an invalid user name was accepted")
	}
}

func TestPercent(t *testing.T) {
	var got []int
	p := &percent{say: func(n int) { got = append(got, n) }}
	for _, s := range []string{"[=  5.0", "% ]\r[== 12.", "0% ]", "[==== 38.4% ]", "[=====100.0%=====]"} {
		p.Write([]byte(s))
	}
	if len(got) != 3 || got[0] != 10 || got[1] != 30 || got[2] != 100 {
		t.Error(got)
	}
}
