@echo off
setlocal
cd /d "%~dp0"

:: Mounts the SSH server from bin\config.json as a Windows drive.
:: The config file is the only configuration source: if it does not
:: exist, sshdrive-driver creates an empty one next to the exe
:: (bin\config.json) - fill in host, user and driveLetter, then run again.

if not exist "bin\sshdrive-driver.exe" (
    echo sshdrive-driver.exe not found, building it first...
    call build.bat
    if %errorlevel% neq 0 (
        echo Build failed.
        pause
        exit /b 1
    )
)

echo Connecting to the server from bin\config.json ...
echo Close this window or press Ctrl+C to disconnect and unmount.
echo.

:: -console keeps this window open with the operations log and, when no
:: password is configured, asks for it without echoing. To run silently
:: in the background instead, use bin\sshdrive-driver.exe -background.
:: SSHDRIVE_WAIT_HANDLED tells the driver that this window already stays
:: open (the pause below), so it must not wait for Enter itself.
set "SSHDRIVE_WAIT_HANDLED=1"
bin\sshdrive-driver.exe -console

echo.
echo Disconnected.
pause
endlocal
