package studio

import (
 "bytes"
 "context"
 "strings"
 "testing"
)

func TestInstallCommands(t *testing.T){
 var page bytes.Buffer
 if err:=Render(context.Background(),&page);err!=nil{t.Fatal(err)}
 if !strings.Contains(page.String(),"cmd/af@main\naf dev ./prompts"){t.Fatal("install and dev must be separate commands")}
}
