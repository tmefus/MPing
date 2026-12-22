@echo off
cd /d "%~dp0"
go build -o bin\mping.exe .\scripts
