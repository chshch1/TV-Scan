package main

// 界面图标：图标以 base64 常量编进二进制，仓库里不需要提交二进制图片文件。
// 想换图标，把 appPNGB64 换成新 PNG 的 base64 即可；exe 文件图标由构建脚本用
// icons/app.ico.b64 生成（见 build.ps1 / .github/workflows/build.yml）。

import (
	"bytes"
	"encoding/base64"
	"image/png"
	"strings"

	"github.com/lxn/walk"
)

// appPNGB64 32×32 应用图标的 PNG（base64）。
const appPNGB64 = "iVBORw0KGgoAAAANSUhEUgAAACAAAAAgCAYAAABzenr0AAAE30lEQVR4nMWXbYxV1RWGn7X2Ofde5qOO6IAfA6jBSQGlpWVQwJZkBAUMpgm9LcFJ42cgEU2pNWKMaX/R2NBMFK3EijbVHxqsMSnK/DFVW+gf4rRFYo2JYRSdqMh4Z+73OXuv/rgyMfEyMDDqSk5yknOy3me/ec86ewsA+bxjzx7PihXRnPaltxt2C8EvAmKmphLUDQry9NDYv57k9dfTE5py4mbO6rsWEbU+KqrLLAQspFOk3SjRCFHFQjhAWtoyNLBzkHzeCUDXmq1Xqsu+oeo6QlL1gCCiU0pgFgDTOOdC8J8HX/vx0X39h2R+/jeZYqm0X+PsYl+vJiIyVbafhMMSl8nFIakdbGttXa5jxfKtGmUXh3rVf93iACISh3rVa5RdPFYs36pC2GzmDZCvW/zLHGbehLA5QlhgPhVEvjkAETWfgrBAQaJvTPirJNGUJF0APUMDzxpAgGBGtZ7g3OTbnTVAMCMTR1x2cSfHC6VJQ5wVQOQcn4yMcdOaqxl49FfkVy5uQOjptz1jAFWhXK2x7kff44Hb1tE6LcufHryZTetXMDJWJjpNJ84cQISxUpVCscKR4WOoCvXE89DdedYuv5KR0dODOCMAFaFQrPCLdcv54OPj9G76PYff+4hM7PAh8PC9G5k1czqVWnLKr2PSAE6VsXKV3iXz+OO2Pl7csYXIKTf+8mE+/GQEEeH8jja237WeepKecr5OGsDMaGvJ0X/PBgDmXXohr+zcSqlcY/P2Z/A+EIJxwzULWXXVAkaL1QlDOSkAVaFaTygUy2x75K8UihVS75l/6UX037uRva+9yd5//AdVwQw2rL6KYDahC6cN4Jzy6UiR/MoeHruvj2f37mfbzhdwqvgQ+PmqHpZ+v5sdfxnA+4AIrFwyj7mzZlCpJSf91ZwSwKninJKknoWXd/HgHevYuOZqHtnWx67nXuWl1wZxqqgKW2+6jsF33ue/7x4FoHValp75l1CdIIwTAogIo6UK5UqN4U8LrL/2h3Se206Seu7M97L0B908vufvmBkAvUu+S0suw/5/vzveo3vOBeOOTApAVShVauRX9vDiH7bw0N0/Zfvulxk48BaqjW4/W9XD4DvvM3ysQOoDLbksl13cydtHhkl9wPtA95yZxLFrZKFJNf0VqwjlasLCy7t47P4+VIRlC+fy9pFhdr/0BquXXQHANYu6KZarfFYocVFnB5FTZl84naHhY+NDqGvGuRPOgqYAIoL3gY62FlSE1Acip8ztmsHO51+l74En8MEYLVc5p20af/7bP5k1czpmxtDwcZwKO54ZoLOjnTSEBkBzA5DZa3/d9JGIUKsn/HbTT9hw/RLe/N8Qd/7uWT4vlqknKWbgVGiZlmW0VCFNAwDfac0BMFqqoKrkMjHZzMn3PDJ77T3JyXZFZkallnDBeefwWaEIQDaOQAQBDCMEw6mOh8yHBohTxYAQbDykTRRSxTgsLrIv9u1fcaGtJcvx0RKZOCITRwQzQgj40Jh4J0RT37jMwIzxEDYVNwsNTQ6robtEXGNBTSoEI44cZhOtZNJlIk4M3aXtbS1PhbR2UDM5Z2ZJ07enThgzSzSTcyGtHWxva3nqWz+aKfm8O7qv/5CkpV4L/oDGWScunlpxQFysGmedBX9A0lLv0X39h8YPp9/m8fz/PfJK4rGOYmAAAAAASUVORK5CYII="

func appPNGBytes() []byte {
	b, err := base64.StdEncoding.DecodeString(strings.Join(strings.Fields(appPNGB64), ""))
	if err != nil {
		return nil
	}
	return b
}

func loadBitmapFromPNG(b []byte) *walk.Bitmap {
	img, err := png.Decode(bytes.NewReader(b))
	if err != nil {
		return nil
	}
	bmp, err := walk.NewBitmapFromImage(img)
	if err != nil {
		return nil
	}
	return bmp
}

func loadIconFromPNG(b []byte) *walk.Icon {
	img, err := png.Decode(bytes.NewReader(b))
	if err != nil {
		return nil
	}
	ic, err := walk.NewIconFromImage(img)
	if err != nil {
		return nil
	}
	return ic
}

var (
	appBitmap *walk.Bitmap // 全局持有，避免位图被回收
	appIcon   *walk.Icon
)

// applyAppIcon 设置窗口图标与顶部品牌图标。
func applyAppIcon(owner *walk.MainWindow, iv *walk.ImageView) {
	if owner == nil {
		return
	}
	data := appPNGBytes()
	if appIcon = loadIconFromPNG(data); appIcon != nil {
		owner.SetIcon(appIcon)
	}
	if appBitmap = loadBitmapFromPNG(data); appBitmap != nil && iv != nil {
		iv.SetImage(appBitmap)
	}
}
