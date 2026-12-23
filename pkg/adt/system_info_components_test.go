package adt

import (
	"context"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
)

// componentsClient returns a client whose /system/components answer is body.
func componentsClient(t *testing.T, body string) *Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/system/components") {
			w.Header().Set("Content-Type", "application/xml")
			_, _ = w.Write([]byte(body))
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	cfg := NewConfig(srv.URL, "TESTUSER", "secret")
	return NewClientWithTransport(cfg, NewTransport(cfg))
}

func TestGetInstalledComponentsAtomFeed(t *testing.T) {
	body := `<?xml version="1.0" encoding="utf-8"?>
<atom:feed xmlns:atom="http://www.w3.org/2005/Atom">
  <atom:entry><atom:id>SAP_BASIS</atom:id><atom:title>758;SAPK-75801INSAPBASIS;0001;SAP Basis Component</atom:title></atom:entry>
  <atom:entry><atom:id>ZDEMO</atom:id><atom:title>100;n/a;0000;Demo; with a semicolon</atom:title></atom:entry>
  <atom:entry><atom:id>ZSHORT</atom:id><atom:title>200</atom:title></atom:entry>
  <atom:entry><atom:id>ZTWO</atom:id><atom:title>300;SP02</atom:title></atom:entry>
  <atom:entry><atom:id>ST-A%2fPI</atom:id><atom:title>01T_731;SAPKITAB9W;0000;Servicetools</atom:title></atom:entry>
  <atom:entry><atom:id>Z%ZZ</atom:id><atom:title>400</atom:title></atom:entry>
</atom:feed>`
	got, err := componentsClient(t, body).GetInstalledComponents(context.Background())
	if err != nil {
		t.Fatalf("GetInstalledComponents: %v", err)
	}
	want := []InstalledComponent{
		{Name: "SAP_BASIS", Release: "758", SupportPack: "SAPK-75801INSAPBASIS", Description: "SAP Basis Component"},
		{Name: "ZDEMO", Release: "100", SupportPack: "", Description: "Demo; with a semicolon"},
		{Name: "ZSHORT", Release: "200"},
		{Name: "ZTWO", Release: "300", SupportPack: "SP02"},
		{Name: "ST-A/PI", Release: "01T_731", SupportPack: "SAPKITAB9W", Description: "Servicetools"},
		{Name: "Z%ZZ", Release: "400"}, // not an encoding: kept as sent
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got  %+v\nwant %+v", got, want)
	}
}

func TestGetInstalledComponentsComponentsRoot(t *testing.T) {
	body := `<?xml version="1.0" encoding="utf-8"?>
<components>
  <component name="ZDEMO" release="100" supportPack="SP01" description="Demo component"/>
</components>`
	got, err := componentsClient(t, body).GetInstalledComponents(context.Background())
	if err != nil {
		t.Fatalf("GetInstalledComponents: %v", err)
	}
	want := []InstalledComponent{{Name: "ZDEMO", Release: "100", SupportPack: "SP01", Description: "Demo component"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got  %+v\nwant %+v", got, want)
	}
}

func TestGetInstalledComponentsUnknownRoot(t *testing.T) {
	body := `<?xml version="1.0" encoding="utf-8"?><other><component name="ZDEMO"/></other>`
	if _, err := componentsClient(t, body).GetInstalledComponents(context.Background()); err == nil {
		t.Fatal("unknown root: want an error")
	}
}
