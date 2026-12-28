@echo off
cd /d "%~dp0"
where go >nul 2>&1 || (echo Install Go first: https://go.dev/dl/ & pause & exit /b 1)
go test ./... || (pause & exit /b 1)
go build -trimpath -ldflags "-s -w -H windowsgui" -o "CS2 Demo Extractor.exe" . || (pause & exit /b 1)
echo Built "CS2 Demo Extractor.exe"
pause
