package debuglog

import (
	"bytes"
	"log"
	"strings"
	"testing"
	"time"
)

func TestPredictionLogCorrelationFields(t *testing.T) {
	var buf bytes.Buffer
	old := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(old)
	PredictionResult("PRIVATE", "thread\nPRIVATE", "turn-1", strings.Repeat("x", 97), time.Time{}, "", "native")
	log.SetOutput(old)
	if strings.Count(buf.String(), "\n") != 1 || !strings.Contains(buf.String(), "prediction result: trigger=unknown thread=- turn=turn-1 command=- elapsed_ms=0 outcome=unknown reason=native") {
		t.Fatalf("unbounded or ambiguous log: %q", buf.String())
	}
}
