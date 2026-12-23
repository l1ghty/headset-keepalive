@echo off
rem Put this file and keepalive.py in the same folder.
rem For autostart: press Win+R, type shell:startup, put a shortcut to this file there.
start "" pythonw "%~dp0keepalive.py" --interval 30 --burst 2 --db -60
