package agent

import "testing"

func TestSanitizeOutboundContent(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "replied_message wrapper echo stripped",
			in:   "[replied_message id=\"om_abc\"]\n[replied interactive card]\n[/replied_message]\n\n[current_message]\n继续吧\n[/current_message]",
			want: "继续吧",
		},
		{
			name: "plain content unchanged",
			in:   "你好，这是正常回复。",
			want: "你好，这是正常回复。",
		},
		{
			name: "wrapper plus real answer keeps answer",
			in:   "[replied_message id=\"om_abc\"]\n[replied image]\n[/replied_message]\n\n好的，马上处理。",
			want: "好的，马上处理。",
		},
		{
			name: "pure wrapper empty result",
			in:   "[replied_message id=\"om_abc\"]\n[replied interactive card]\n[/replied_message]",
			want: "",
		},
		{
			name: "empty input",
			in:   "",
			want: "",
		},
		{
			name: "tool echo stripped",
			in:   "[tool_use: exec, args: {\"action\":\"run\"}] 结果如下",
			want: "结果如下",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := sanitizeOutboundContent(c.in)
			if got != c.want {
				t.Errorf("sanitizeOutboundContent(%q) = %q, want %q", c.in, got, c.want)
			}
		})
	}
}
