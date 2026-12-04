package check

import (
	"context"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/nodeping/terraform-provider-nodeping/internal/client"
)

type credentials struct {
	Username types.String
	Password types.String
}

func TestCredentialsNodePingDoesNotReturnAreKept(t *testing.T) {
	model := CheckResourceModel{
		Username: types.StringValue("admin"),
		Password: types.StringValue("s3cret"),
	}

	(&CheckResource{}).mapCheckToModel(context.Background(), httpCheck(""), &model)

	assertCredentials(t, credentials{types.StringValue("admin"), types.StringValue("s3cret")}, model)
}

func TestAUsernameReturnedByNodePingReplacesTheKnownOne(t *testing.T) {
	model := CheckResourceModel{Username: types.StringValue("admin")}

	(&CheckResource{}).mapCheckToModel(context.Background(), httpCheck("changed-in-nodeping"), &model)

	assertCredentials(t, credentials{types.StringValue("changed-in-nodeping"), types.StringNull()}, model)
}

func httpCheck(username string) *client.Check {
	return &client.Check{
		ID:         "201401131142Z6ERP-ABCDEFGH",
		Type:       "HTTP",
		Parameters: client.CheckParameters{Target: "https://example.com/health", Username: username},
	}
}

func assertCredentials(t *testing.T, want credentials, model CheckResourceModel) {
	t.Helper()
	if got := (credentials{model.Username, model.Password}); got != want {
		t.Errorf("credentials = %+v, want %+v", got, want)
	}
}

// contentFlags holds the optional booleans the API reports even when unset.
type contentFlags struct {
	Invert types.Bool
	Follow types.Bool
}

func TestReadingOptionalBooleansFromTheAPI(t *testing.T) {
	cases := map[string]struct {
		prior    contentFlags
		apiValue interface{}
		want     contentFlags
	}{
		"API false for a value left unset stays unset": {
			prior:    contentFlags{types.BoolNull(), types.BoolNull()},
			apiValue: false,
			want:     contentFlags{types.BoolNull(), types.BoolNull()},
		},
		"API false for a value set to false stays false": {
			prior:    contentFlags{types.BoolValue(false), types.BoolValue(false)},
			apiValue: false,
			want:     contentFlags{types.BoolValue(false), types.BoolValue(false)},
		},
		"API true for a value left unset is reported as drift": {
			prior:    contentFlags{types.BoolNull(), types.BoolNull()},
			apiValue: true,
			want:     contentFlags{types.BoolValue(true), types.BoolValue(true)},
		},
		"API true for a value set to false is reported as drift": {
			prior:    contentFlags{types.BoolValue(false), types.BoolValue(false)},
			apiValue: "true",
			want:     contentFlags{types.BoolValue(true), types.BoolValue(true)},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			model := CheckResourceModel{Invert: tc.prior.Invert, Follow: tc.prior.Follow}
			check := &client.Check{Parameters: client.CheckParameters{Invert: tc.apiValue, Follow: tc.apiValue}}

			(&CheckResource{}).mapCheckToModel(context.Background(), check, &model)

			got := contentFlags{Invert: model.Invert, Follow: model.Follow}
			if got != tc.want {
				t.Errorf("got %+v, want %+v", got, tc.want)
			}
		})
	}
}
