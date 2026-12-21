Unicode true
!include "MUI2.nsh"

!ifndef VERSION
!define VERSION "1.0.8"
!endif
!ifndef STAGE
!error "STAGE is required"
!endif
!ifndef OUTFILE
!error "OUTFILE is required"
!endif
!ifndef ICON
!define ICON "app-icon.ico"
!endif

Name "好看视频"
OutFile "${OUTFILE}"
InstallDir "$LOCALAPPDATA\Programs\YingShi"
RequestExecutionLevel user
Icon "${ICON}"
UninstallIcon "${ICON}"
VIProductVersion "${VERSION}.0"
VIAddVersionKey /LANG=2052 "ProductName" "好看视频"
VIAddVersionKey /LANG=2052 "FileDescription" "好看视频安装程序（Go 重构版）"
VIAddVersionKey /LANG=2052 "FileVersion" "${VERSION}"
VIAddVersionKey /LANG=2052 "ProductVersion" "${VERSION}"
VIAddVersionKey /LANG=2052 "LegalCopyright" "第三方组件遵循各自授权"
SetCompressor /SOLID lzma
!define MUI_ABORTWARNING
!define MUI_FINISHPAGE_RUN "$INSTDIR\好看视频.exe"
!define MUI_FINISHPAGE_RUN_PARAMETERS "desktop"
!insertmacro MUI_PAGE_WELCOME
!insertmacro MUI_PAGE_DIRECTORY
!insertmacro MUI_PAGE_INSTFILES
!insertmacro MUI_PAGE_FINISH
!insertmacro MUI_UNPAGE_CONFIRM
!insertmacro MUI_UNPAGE_INSTFILES
!insertmacro MUI_LANGUAGE "SimpChinese"

Section "好看视频"
  SetOutPath "$INSTDIR"
  File /r "${STAGE}\*"
  WriteUninstaller "$INSTDIR\Uninstall.exe"
  ; Remove the executable name used by earlier versions.
  Delete "$INSTDIR\yingshi.exe"
  CreateDirectory "$SMPROGRAMS\好看视频"
  CreateShortcut "$SMPROGRAMS\好看视频\好看视频.lnk" "$INSTDIR\好看视频.exe" "desktop" "$INSTDIR\app-icon.ico"
  CreateShortcut "$SMPROGRAMS\好看视频\好看视频（D3D11 兼容渲染）.lnk" "$INSTDIR\好看视频.exe" "desktop --software-render" "$INSTDIR\app-icon.ico"
  CreateShortcut "$SMPROGRAMS\好看视频\卸载好看视频.lnk" "$INSTDIR\Uninstall.exe"
  CreateShortcut "$DESKTOP\好看视频.lnk" "$INSTDIR\好看视频.exe" "desktop" "$INSTDIR\app-icon.ico"
  WriteRegStr HKCU "Software\Microsoft\Windows\CurrentVersion\Uninstall\YingShi" "DisplayName" "好看视频"
  WriteRegStr HKCU "Software\Microsoft\Windows\CurrentVersion\Uninstall\YingShi" "DisplayVersion" "${VERSION}"
  WriteRegStr HKCU "Software\Microsoft\Windows\CurrentVersion\Uninstall\YingShi" "DisplayIcon" "$INSTDIR\app-icon.ico"
  WriteRegStr HKCU "Software\Microsoft\Windows\CurrentVersion\Uninstall\YingShi" "InstallLocation" "$INSTDIR"
  WriteRegStr HKCU "Software\Microsoft\Windows\CurrentVersion\Uninstall\YingShi" "UninstallString" '"$INSTDIR\Uninstall.exe"'
  WriteRegDWORD HKCU "Software\Microsoft\Windows\CurrentVersion\Uninstall\YingShi" "NoModify" 1
  WriteRegDWORD HKCU "Software\Microsoft\Windows\CurrentVersion\Uninstall\YingShi" "NoRepair" 1
SectionEnd

Section "Uninstall"
  RMDir /r "$INSTDIR"
  Delete "$DESKTOP\好看视频.lnk"
  RMDir /r "$SMPROGRAMS\好看视频"
  DeleteRegKey HKCU "Software\Microsoft\Windows\CurrentVersion\Uninstall\YingShi"
SectionEnd
