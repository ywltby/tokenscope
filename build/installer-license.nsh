; Included before MUI_PAGE_DIRECTORY, in MyGo's private NSIS work directory.
!define TS_NATIVE_LICENSE_PAGE
!define MUI_PAGE_CUSTOMFUNCTION_PRE TSConsentPagePre
!define MUI_PAGE_CUSTOMFUNCTION_LEAVE TSConsentPageLeave
!define MUI_LICENSEPAGE_CHECKBOX
!define MUI_LICENSEPAGE_CHECKBOX_TEXT "$(TSConsentCheckbox)"
!define MUI_LICENSEPAGE_BUTTON "$(^NextBtn)"
!define MUI_LICENSEPAGE_TEXT_TOP "$(TSConsentRead)"
!define MUI_LICENSEPAGE_TEXT_BOTTOM "$(TSConsentContinue)"
!insertmacro MUI_PAGE_LICENSE "agreements.txt"
