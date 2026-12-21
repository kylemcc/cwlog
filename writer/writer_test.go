package writer

import (
	"context"
	"errors"
	"io"
	"reflect"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatchlogs"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatchlogs/types"
)

type mockLogsAPI struct {
	Client
	events []types.InputLogEvent
}

// PutLogEvents implements Client
func (m *mockLogsAPI) PutLogEvents(_ context.Context, input *cloudwatchlogs.PutLogEventsInput, _ ...func(*cloudwatchlogs.Options)) (*cloudwatchlogs.PutLogEventsOutput, error) {
	m.events = append(m.events, input.LogEvents...)
	return &cloudwatchlogs.PutLogEventsOutput{}, nil
}

func newLogsCLientTest() *mockLogsAPI {
	return &mockLogsAPI{}
}

type mockStdin struct {
	cnt  int
	data [][]byte
}

func newTestInput(input [][]byte) io.Reader {
	return &mockStdin{data: input}
}

// Read implements io.Reader
func (m *mockStdin) Read(b []byte) (int, error) {
	if m.cnt >= len(m.data) {
		return 0, io.EOF
	}

	d := m.data[m.cnt]
	copy(b, d)
	m.cnt++
	return len(d), nil
}

func mockNow() func() int64 {
	cnt := int64(0)
	return func() int64 {
		cnt++
		return cnt
	}
}

func TestWriter(t *testing.T) {
	type Events = []types.InputLogEvent

	cases := []struct {
		name     string
		input    io.Reader
		expected Events
	}{
		{
			"empty input",
			newTestInput(nil),
			nil,
		},
		{
			"single string",
			newTestInput([][]byte{
				[]byte("test input\n"),
			}),
			Events{
				{
					Message:   aws.String("test input"),
					Timestamp: aws.Int64(1),
				},
			},
		},
		{
			"multiple strings",
			newTestInput([][]byte{
				[]byte("test input\n"),
				[]byte("different test input\n"),
				[]byte("totally important log data\n"),
			}),
			Events{
				{
					Message:   aws.String("test input"),
					Timestamp: aws.Int64(1),
				},
				{
					Message:   aws.String("different test input"),
					Timestamp: aws.Int64(2),
				},
				{
					Message:   aws.String("totally important log data"),
					Timestamp: aws.Int64(3),
				},
			},
		},
		{
			"no ending newline",
			newTestInput([][]byte{
				[]byte("test input\n"),
				[]byte("no newline at the end"),
			}),
			Events{
				{
					Message:   aws.String("test input"),
					Timestamp: aws.Int64(1),
				},
				{
					Message:   aws.String("no newline at the end"),
					Timestamp: aws.Int64(2),
				},
			},
		},
		{
			"empty lines",
			newTestInput([][]byte{
				[]byte("test input\n"),
				[]byte("\n"),
				[]byte("more input\n"),
				[]byte("\n"),
			}),
			Events{
				{
					Message:   aws.String("test input"),
					Timestamp: aws.Int64(1),
				},
				{
					Message:   aws.String("\u0000"),
					Timestamp: aws.Int64(2),
				},
				{
					Message:   aws.String("more input"),
					Timestamp: aws.Int64(3),
				},
				{
					Message:   aws.String("\u0000"),
					Timestamp: aws.Int64(4),
				},
			},
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			now = mockNow()

			logsClient := newLogsCLientTest()
			w := New("group", "stream", logsClient)

			_, err := io.Copy(w, c.input)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			if err := w.Close(); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			if !reflect.DeepEqual(c.expected, logsClient.events) {
				t.Errorf("log events did not matchc: got=%#v want=%#v", logsClient.events, c.expected)
			}
		})
	}
}

// mockMissingAPI behaves like CloudWatch Logs when the log group and/or log
// stream do not exist
type mockMissingAPI struct {
	mockLogsAPI
	group, stream bool
}

func (m *mockMissingAPI) PutLogEvents(ctx context.Context, input *cloudwatchlogs.PutLogEventsInput, opts ...func(*cloudwatchlogs.Options)) (*cloudwatchlogs.PutLogEventsOutput, error) {
	if !m.group || !m.stream {
		return nil, &types.ResourceNotFoundException{}
	}
	return m.mockLogsAPI.PutLogEvents(ctx, input, opts...)
}

func (m *mockMissingAPI) CreateLogStream(context.Context, *cloudwatchlogs.CreateLogStreamInput, ...func(*cloudwatchlogs.Options)) (*cloudwatchlogs.CreateLogStreamOutput, error) {
	if !m.group {
		return nil, &types.ResourceNotFoundException{}
	}
	m.stream = true
	return &cloudwatchlogs.CreateLogStreamOutput{}, nil
}

func (m *mockMissingAPI) CreateLogGroup(context.Context, *cloudwatchlogs.CreateLogGroupInput, ...func(*cloudwatchlogs.Options)) (*cloudwatchlogs.CreateLogGroupOutput, error) {
	m.group = true
	return &cloudwatchlogs.CreateLogGroupOutput{}, nil
}

func TestWriterCreatesMissingResources(t *testing.T) {
	for _, group := range []bool{true, false} {
		client := &mockMissingAPI{group: group}
		w := New("group", "stream", client)

		if _, err := io.WriteString(w, "test input\n"); err != nil {
			t.Fatalf("group exists=%v: unexpected error: %v", group, err)
		}
		if err := w.Close(); err != nil {
			t.Fatalf("group exists=%v: unexpected error: %v", group, err)
		}
		if len(client.events) != 1 || *client.events[0].Message != "test input" {
			t.Errorf("group exists=%v: unexpected events: %#v", group, client.events)
		}
	}
}

var errPut = errors.New("put failed")

type mockFailingAPI struct {
	Client
}

func (mockFailingAPI) PutLogEvents(context.Context, *cloudwatchlogs.PutLogEventsInput, ...func(*cloudwatchlogs.Options)) (*cloudwatchlogs.PutLogEventsOutput, error) {
	return nil, errPut
}

func TestCloseReturnsEarlierFlushError(t *testing.T) {
	w := New("group", "stream", mockFailingAPI{})
	w.appendEvent("test input")

	// drains the buffer, leaving nothing for Close to flush
	if err := w.Flush(); err != errPut {
		t.Fatalf("unexpected error from Flush: got=%v want=%v", err, errPut)
	}
	if err := w.Close(); err != errPut {
		t.Errorf("unexpected error from Close: got=%v want=%v", err, errPut)
	}
}
