@echo off
setlocal
cd /d "%~dp0"

if not exist "vault-1pb\petavault.json" (
    echo Initializing 1,000,000 GB (1 PB) software-defined RS(8+2) pool...
    .\petavault.exe init --dir .\vault-1pb --capacity-gb 1000000 --profile balanced
)

echo.
echo Starting PetaVault...
echo   Web Drive UI : http://localhost:8080
echo   S3 API       : http://localhost:9000
echo.
start "" "http://localhost:8080"
.\petavault.exe serve --dir .\vault-1pb --addr :8080 --s3-addr :9000
endlocal
