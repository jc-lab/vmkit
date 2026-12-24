package deploy

import (
	"bytes"
	"encoding/xml"
	"errors"
	"strings"
	"text/template"
)

// Answers are the settings of the new Windows.
type Answers struct {
	ComputerName string // empty = chosen by Windows
	User         string // a local administrator; default "user"
	Password     string // may be empty
	// AutoLogon signs the user in at every start.
	AutoLogon  bool
	Locale     string // such as "ko-KR"; default: the image's language
	TimeZone   string // such as "Korea Standard Time"
	ProductKey string
}

var unattendTemplate = template.Must(template.New("").Funcs(template.FuncMap{"x": func(s string) (string, error) {
	var b bytes.Buffer
	err := xml.EscapeText(&b, []byte(s))
	return b.String(), err
}}).Parse(`<?xml version="1.0" encoding="utf-8"?>
<unattend xmlns="urn:schemas-microsoft-com:unattend" xmlns:wcm="http://schemas.microsoft.com/WMIConfig/2002/State">
{{define "id"}}processorArchitecture="{{.}}" publicKeyToken="31bf3856ad364e35" language="neutral" versionScope="nonSxS"{{end -}}
  <settings pass="specialize">
    <component name="Microsoft-Windows-Shell-Setup" {{template "id" .Arch}}>
      <ComputerName>{{if .ComputerName}}{{x .ComputerName}}{{else}}*{{end}}</ComputerName>
{{- if .TimeZone}}
      <TimeZone>{{x .TimeZone}}</TimeZone>
{{- end}}
{{- if .ProductKey}}
      <ProductKey>{{x .ProductKey}}</ProductKey>
{{- end}}
    </component>
  </settings>
  <settings pass="oobeSystem">
{{- if .Locale}}
    <component name="Microsoft-Windows-International-Core" {{template "id" .Arch}}>
      <InputLocale>{{x .Locale}}</InputLocale>
      <SystemLocale>{{x .Locale}}</SystemLocale>
      <UILanguage>{{x .Locale}}</UILanguage>
      <UserLocale>{{x .Locale}}</UserLocale>
    </component>
{{- end}}
    <component name="Microsoft-Windows-Shell-Setup" {{template "id" .Arch}}>
{{- if .AutoLogon}}
      <AutoLogon>
        <Username>{{x .User}}</Username>
        <Password><Value>{{x .Password}}</Value><PlainText>true</PlainText></Password>
        <Enabled>true</Enabled>
        <LogonCount>9999999</LogonCount>
      </AutoLogon>
{{- end}}
      <OOBE>
        <HideEULAPage>true</HideEULAPage>
        <HideOEMRegistrationScreen>true</HideOEMRegistrationScreen>
        <HideOnlineAccountScreens>true</HideOnlineAccountScreens>
        <HideWirelessSetupInOOBE>true</HideWirelessSetupInOOBE>
        <ProtectYourPC>3</ProtectYourPC>
      </OOBE>
      <UserAccounts>
        <LocalAccounts>
          <LocalAccount wcm:action="add">
            <Name>{{x .User}}</Name>
            <Group>Administrators</Group>
            <Password><Value>{{x .Password}}</Value><PlainText>true</PlainText></Password>
          </LocalAccount>
        </LocalAccounts>
      </UserAccounts>
    </component>
  </settings>
</unattend>
`))

// XML returns the answer file for an architecture.
func (a Answers) XML(arch string) ([]byte, error) {
	if a.User == "" {
		a.User = "user"
	}
	if len([]rune(a.User)) > 20 || strings.ContainsAny(a.User, `"/\[]:;|=,+*?<>@`) {
		return nil, errors.New("the user name is not valid for Windows")
	}
	if len(a.ComputerName) > 15 {
		return nil, errors.New("the computer name is longer than 15 characters")
	}
	var b bytes.Buffer
	err := unattendTemplate.Execute(&b, struct {
		Answers
		Arch string
	}{a, arch})
	return b.Bytes(), err
}
