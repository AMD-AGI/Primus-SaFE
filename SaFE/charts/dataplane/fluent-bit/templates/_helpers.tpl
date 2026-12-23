{{- /*
fluent-bit.luaCode is a Lua script, the text of a file, as a lua filter's inline code on one line. fluent-operator
v3.1.0 joins the lines of inline code with "; ", except after a line that starts with function, if, for, else or end,
which breaks any other statement that goes on over several lines: a table's "{" becomes "{;", and fluent-bit does not
start. A comment would run to the end of the one line, so a script may not have any.
*/}}
{{- define "fluent-bit.luaCode" -}}
{{- $code := trim . -}}
{{- if not $code -}}
{{- fail "the lua script is missing or empty" -}}
{{- end -}}
{{- if contains "--" $code -}}
{{- fail "a lua script is rendered on one line, so it may not contain a comment (--)" -}}
{{- end -}}
{{- regexReplaceAll "\\s*\\n\\s*" $code " " -}}
{{- end -}}
