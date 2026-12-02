package wrapper

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"runtime"
	"strings"

	"github.com/kxn/codex-remote-feishu/internal/execlaunch"
)

func newPredictionHTTPClient() *http.Client {
	if runtime.GOOS != "darwin" {
		return &http.Client{}
	}
	return &http.Client{Transport: macOSPredictionHTTPTransport{}}
}

var errPredictionNativeHTTP = errors.New("native prediction HTTP request failed")

// Prediction uses explicit Bearer authentication. Native Basic/Digest challenge
// handling may replay a request and is outside this transport's caller contract.
type macOSPredictionHTTPTransport struct{}

func (macOSPredictionHTTPTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	if request.Body != nil {
		defer request.Body.Close()
	}
	if err := request.Context().Err(); err != nil {
		return nil, err
	}
	var body []byte
	if request.Body != nil {
		var err error
		body, err = io.ReadAll(request.Body)
		if err != nil {
			return nil, errPredictionNativeHTTP
		}
	}
	payload, err := json.Marshal(struct {
		URL, Method, Host, Body string
		Headers                 http.Header
	}{request.URL.String(), request.Method, request.Host, base64.StdEncoding.EncodeToString(body), request.Header})
	if err != nil {
		return nil, errPredictionNativeHTTP
	}
	literal, err := json.Marshal(string(payload))
	if err != nil {
		return nil, errPredictionNativeHTTP
	}
	// Request data travels only through the owned helper's private pipes.
	cmd := execlaunch.CommandContext(request.Context(), "/usr/bin/osascript", "-l", "JavaScript", "-")
	cmd.Stdin = strings.NewReader(macOSPredictionHTTPScript + "\nfunction run() { return performRequest(JSON.parse(" + string(literal) + ")); }\n")
	raw, err := cmd.Output()
	if contextErr := request.Context().Err(); contextErr != nil {
		return nil, contextErr
	}
	if err != nil {
		return nil, errPredictionNativeHTTP
	}
	var result struct {
		Status  int
		Headers http.Header
		Body    string
		Error   bool
	}
	if json.Unmarshal(raw, &result) != nil || result.Error || result.Status < 100 {
		return nil, errPredictionNativeHTTP
	}
	body, err = base64.StdEncoding.DecodeString(result.Body)
	if err != nil {
		return nil, errPredictionNativeHTTP
	}
	headers := make(http.Header, len(result.Headers))
	for key, values := range result.Headers {
		for _, value := range values {
			headers.Add(key, value)
		}
	}
	return &http.Response{
		StatusCode:    result.Status,
		Status:        fmt.Sprintf("%d %s", result.Status, http.StatusText(result.Status)),
		Header:        headers,
		Body:          io.NopCloser(bytes.NewReader(body)),
		ContentLength: int64(len(body)),
		Request:       request,
	}, nil
}

// The native URL loading system owns system proxy selection, PAC evaluation and
// ordered proxy fallback. NSURLConnection's public delegate can reject redirects
// without an Objective-C completion block, which JXA cannot invoke safely.
const macOSPredictionHTTPScript = `
ObjC.import('Foundation');
ObjC.import('CFNetwork');
let complete = false;
let response = $();
let failed = false;
const data = $.NSMutableData.data;
ObjC.registerSubclass({
    name: 'PredictionHTTPDelegate', superclass: 'NSObject', protocols: ['NSURLConnectionDataDelegate'], methods: {
        'connection:willSendRequest:redirectResponse:': {
            types: ['id', ['id', 'id', 'id']],
            implementation: function(connection, request, redirectResponse) {
                return ObjC.unwrap(redirectResponse) ? $() : request;
            }
        },
        'connection:didReceiveResponse:': {
            types: ['void', ['id', 'id']],
            implementation: function(connection, value) { response = value; }
        },
        'connection:didReceiveData:': {
            types: ['void', ['id', 'id']],
            implementation: function(connection, chunk) { data.appendData(chunk); }
        },
        'connectionDidFinishLoading:': {
            types: ['void', ['id']],
            implementation: function(connection) { complete = true; }
        },
        'connection:didFailWithError:': {
            types: ['void', ['id', 'id']],
            implementation: function(connection, error) { failed = true; complete = true; }
        },
        'connectionShouldUseCredentialStorage:': {
            types: ['bool', ['id']],
            implementation: function(connection) { return false; }
        },
        'connection:willSendRequestForAuthenticationChallenge:': {
            types: ['void', ['id', 'id']],
            implementation: function(connection, challenge) {
                if (ObjC.unwrap(challenge.protectionSpace.authenticationMethod) === 'NSURLAuthenticationMethodServerTrust') {
                    challenge.sender.performDefaultHandlingForAuthenticationChallenge(challenge);
                } else {
                    challenge.sender.continueWithoutCredentialForAuthenticationChallenge(challenge);
                }
            }
        },
        'connection:willCacheResponse:': {
            types: ['id', ['id', 'id']],
            implementation: function(connection, cachedResponse) { return $(); }
        }
    }
});
function performRequest(input) {
    const request = $.NSMutableURLRequest.requestWithURL($.NSURL.URLWithString(input.URL));
    request.HTTPMethod = input.Method;
    request.cachePolicy = 1; // NSURLRequestReloadIgnoringLocalCacheData
    request.HTTPShouldHandleCookies = false;
    Object.keys(input.Headers || {}).forEach(key => {
        input.Headers[key].forEach((value, index) => {
            if (index === 0) request.setValueForHTTPHeaderField(value, key);
            else request.addValueForHTTPHeaderField(value, key);
        });
    });
    if (input.Host) request.setValueForHTTPHeaderField(input.Host, 'Host');
    if (input.Body) request.HTTPBody = $.NSData.alloc.initWithBase64EncodedStringOptions(input.Body, 0);
    const delegate = $.PredictionHTTPDelegate.alloc.init;
    const connection = $.NSURLConnection.alloc.initWithRequestDelegateStartImmediately(request, delegate, false);
    if (!ObjC.unwrap(connection)) return JSON.stringify({Error: true});
    connection.scheduleInRunLoopForMode($.NSRunLoop.currentRunLoop, $.NSDefaultRunLoopMode);
    connection.start;
    while (!complete) {
        $.NSRunLoop.currentRunLoop.runUntilDate($.NSDate.dateWithTimeIntervalSinceNow(0.01));
    }
    if (failed || !ObjC.unwrap(response)) return JSON.stringify({Error: true});
    const fields = ObjC.deepUnwrap(response.allHeaderFields);
    const headers = {};
    Object.keys(fields).forEach(key => { headers[key] = [String(fields[key])]; });
    return JSON.stringify({
        Status: Number(response.statusCode), Headers: headers,
        Body: ObjC.unwrap(data.base64EncodedStringWithOptions(0))
    });
}
`
