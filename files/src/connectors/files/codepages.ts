/**
 * The lettering a FoxPro or dBASE file is written in. Such a file says it in one byte near its start; the text in
 * it is one byte a letter (two for Japanese, Chinese and Korean), and which letter a byte stands for depends on
 * that. The Windows pages are read by the runtime's own decoder. The older DOS pages are not known to it, so their
 * upper halves are written out here (the lower half of every one of them is plain ASCII).
 */

/** The upper half (bytes 128 to 255) of each DOS page, in order. */
const DOS: Record<number, string> = {
  437:
    "ÇüéâäàåçêëèïîìÄÅÉæÆôöòûùÿÖÜ¢£¥₧ƒáíóúñÑªº¿⌐¬½¼¡«»░▒▓│┤╡╢╖╕╣║╗╝╜╛┐" +
    "└┴┬├─┼╞╟╚╔╩╦╠═╬╧╨╤╥╙╘╒╓╫╪┘┌█▄▌▐▀αßΓπΣσµτΦΘΩδ∞φε∩≡±≥≤⌠⌡÷≈°∙·√ⁿ²■ ",
  850:
    "ÇüéâäàåçêëèïîìÄÅÉæÆôöòûùÿÖÜø£Ø×ƒáíóúñÑªº¿®¬½¼¡«»░▒▓│┤ÁÂÀ©╣║╗╝¢¥┐" +
    "└┴┬├─┼ãÃ╚╔╩╦╠═╬¤ðÐÊËÈıÍÎÏ┘┌█▄¦Ì▀ÓßÔÒõÕµþÞÚÛÙýÝ¯´­±‗¾¶§÷¸°¨·¹³²■ ",
  852:
    "ÇüéâäůćçłëŐőîŹÄĆÉĹĺôöĽľŚśÖÜŤťŁ×čáíóúĄąŽžĘę¬źČş«»░▒▓│┤ÁÂĚŞ╣║╗╝Żż┐" +
    "└┴┬├─┼Ăă╚╔╩╦╠═╬¤đĐĎËďŇÍÎě┘┌█▄ŢŮ▀ÓßÔŃńňŠšŔÚŕŰýÝţ´­˝˛ˇ˘§÷¸°¨˙űŘř■ ",
  857:
    "ÇüéâäàåçêëèïîıÄÅÉæÆôöòûùİÖÜø£ØŞşáíóúñÑĞğ¿®¬½¼¡«»░▒▓│┤ÁÂÀ©╣║╗╝¢¥┐" +
    "└┴┬├─┼ãÃ╚╔╩╦╠═╬¤ºªÊËÈ�ÍÎÏ┘┌█▄¦Ì▀ÓßÔÒõÕµ�×ÚÛÙìÿ¯´­±�¾¶§÷¸°¨·¹³²■ ",
  861:
    "ÇüéâäàåçêëèÐðÞÄÅÉæÆôöþûÝýÖÜø£Ø₧ƒáíóúÁÍÓÚ¿⌐¬½¼¡«»░▒▓│┤╡╢╖╕╣║╗╝╜╛┐" +
    "└┴┬├─┼╞╟╚╔╩╦╠═╬╧╨╤╥╙╘╒╓╫╪┘┌█▄▌▐▀αßΓπΣσµτΦΘΩδ∞φε∩≡±≥≤⌠⌡÷≈°∙·√ⁿ²■ ",
  865:
    "ÇüéâäàåçêëèïîìÄÅÉæÆôöòûùÿÖÜø£Ø₧ƒáíóúñÑªº¿⌐¬½¼¡«¤░▒▓│┤╡╢╖╕╣║╗╝╜╛┐" +
    "└┴┬├─┼╞╟╚╔╩╦╠═╬╧╨╤╥╙╘╒╓╫╪┘┌█▄▌▐▀αßΓπΣσµτΦΘΩδ∞φε∩≡±≥≤⌠⌡÷≈°∙·√ⁿ²■ ",
  866:
    "АБВГДЕЖЗИЙКЛМНОПРСТУФХЦЧШЩЪЫЬЭЮЯабвгдежзийклмноп░▒▓│┤╡╢╖╕╣║╗╝╜╛┐" +
    "└┴┬├─┼╞╟╚╔╩╦╠═╬╧╨╤╥╙╘╒╓╫╪┘┌█▄▌▐▀рстуфхцчшщъыьэюяЁёЄєЇїЎў°∙·√№¤■ ",
  737:
    "ΑΒΓΔΕΖΗΘΙΚΛΜΝΞΟΠΡΣΤΥΦΧΨΩαβγδεζηθικλμνξοπρσςτυφχψ░▒▓│┤╡╢╖╕╣║╗╝╜╛┐" +
    "└┴┬├─┼╞╟╚╔╩╦╠═╬╧╨╤╥╙╘╒╓╫╪┘┌█▄▌▐▀ωάέήϊίόύϋώΆΈΉΊΌΎΏ±≥≤ΪΫ÷≈°∙·√ⁿ²■ ",
};

/** The byte a file carries, and the page it means. */
const PAGE_OF_MARK: Record<number, number> = {
  0x01: 437,
  0x02: 850,
  0x03: 1252,
  0x04: 10000,
  0x64: 852,
  0x65: 866,
  0x66: 865,
  0x67: 861,
  0x6a: 737,
  0x6b: 857,
  0x78: 950,
  0x79: 949,
  0x7a: 936,
  0x7b: 932,
  0x7c: 874,
  0x7d: 1255,
  0x7e: 1256,
  0x96: 10007,
  0xc8: 1250,
  0xc9: 1251,
  0xca: 1254,
  0xcb: 1253,
  0xcc: 1257,
};

/** The pages the runtime reads itself, by the name it knows each by. */
const RUNTIME: Record<number, string> = {
  874: "windows-874",
  932: "shift_jis",
  936: "gbk",
  949: "euc-kr",
  950: "big5",
  1250: "windows-1250",
  1251: "windows-1251",
  1252: "windows-1252",
  1253: "windows-1253",
  1254: "windows-1254",
  1255: "windows-1255",
  1256: "windows-1256",
  1257: "windows-1257",
  10000: "macintosh",
  10007: "x-mac-cyrillic",
};

export interface Lettering {
  /** The page number, as FoxPro names it (1252, 852, 932). */
  page: number;
  /** False when the file names no page, or one that is not read: it is then read as Western Windows text. */
  known: boolean;
  decode(bytes: Uint8Array): string;
}

const decoders = new Map<number, (bytes: Uint8Array) => string>();

function decoderOf(page: number): ((bytes: Uint8Array) => string) | undefined {
  const made = decoders.get(page);
  if (made) return made;
  let decode: ((bytes: Uint8Array) => string) | undefined;
  const upper = DOS[page];
  if (upper)
    decode = (bytes) => {
      let text = "";
      for (const byte of bytes) text += byte < 128 ? String.fromCharCode(byte) : upper[byte - 128]!;
      return text;
    };
  else if (RUNTIME[page]) {
    try {
      const decoder = new TextDecoder(RUNTIME[page]);
      decode = (bytes) => decoder.decode(bytes);
    } catch {
      // A runtime built without that page: the file is read as Western Windows text, and that is said.
    }
  }
  if (decode) decoders.set(page, decode);
  return decode;
}

/** The lettering for the byte a file carries. */
export function letteringOf(mark: number): Lettering {
  const page = PAGE_OF_MARK[mark];
  const decode = page ? decoderOf(page) : undefined;
  if (page && decode) return { page, known: true, decode };
  return { page: 1252, known: false, decode: decoderOf(1252) ?? ((bytes) => Buffer.from(bytes).toString("latin1")) };
}
