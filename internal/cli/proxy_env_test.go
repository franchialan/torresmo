package cli

import (
	"reflect"
	"strings"
	"testing"
)

func TestServiceEnvLines(t *testing.T) {
	cases := []struct {
		name    string
		service string
		ports   []envPort
		want    []string
	}{
		{
			name:    "single port keeps the simple keys",
			service: "redis",
			ports:   []envPort{{Name: "redis", TargetPort: 6379, LocalPort: 6379}},
			want:    []string{"REDIS_HOST=127.0.0.1", "REDIS_PORT=6379"},
		},
		{
			name:    "named ports get one key each and HOST once",
			service: "nats",
			ports: []envPort{
				{Name: "client", TargetPort: 4222, LocalPort: 4222},
				{Name: "monitor", TargetPort: 8222, LocalPort: 8222},
			},
			want: []string{"NATS_HOST=127.0.0.1", "NATS_PORT=4222", "NATS_CLIENT_PORT=4222", "NATS_MONITOR_PORT=8222"},
		},
		{
			name:    "unnamed ports fall back to the port number",
			service: "my-api",
			ports: []envPort{
				{TargetPort: 8080, LocalPort: 18080},
				{TargetPort: 9090, LocalPort: 19090},
			},
			want: []string{"MY_API_HOST=127.0.0.1", "MY_API_PORT=18080", "MY_API_PORT_8080=18080", "MY_API_PORT_9090=19090"},
		},
		{
			name:    "colliding port names do not repeat a key",
			service: "web",
			ports: []envPort{
				{Name: "http", TargetPort: 80, LocalPort: 80},
				{Name: "HTTP", TargetPort: 8080, LocalPort: 8080},
			},
			want: []string{"WEB_HOST=127.0.0.1", "WEB_PORT=80", "WEB_HTTP_PORT=80", "WEB_PORT_8080=8080"},
		},
		{name: "no ports", service: "x", ports: nil, want: nil},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := serviceEnvLines(tc.service, tc.ports)
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("got  %q\nwant %q", got, tc.want)
			}
			keys := map[string]bool{}
			for _, l := range got {
				k, _, _ := strings.Cut(l, "=")
				if keys[k] {
					t.Errorf("duplicate key %s", k)
				}
				keys[k] = true
			}
		})
	}
}
